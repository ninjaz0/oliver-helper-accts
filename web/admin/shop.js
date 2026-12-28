// Shop administration: products, orders, money, invitations and price groups.
// Nothing here is part of /api/state. Every view loads when it is opened.
import { api, createLatestRequest } from '../api.js';
import { enter, morph } from '../motion.js';
import { copyFrom, endOfLocalDayISO, esc, fmtDate, fmtDateTime, labelled, setBusy } from '../format.js';
import { couponText, limitText, presets, untilText, wayNames, wayText } from '../coupons.js';
import { giftFile, giftFileName, giftStates } from '../gifts.js';
import { dueButton, dueText, readSteps } from '../invites.js';
import { discounted, losing, moon, priceParts, reachText } from '../levels.js';
import { menu, menuItem } from '../menu.js';
import { teamParts } from '../teams.js';
import { effects, entriesTable, forCard, newIdem, orderStatus, parseYuan, productTerms, purchaseNote, topupNames, yuan } from '../shop.js';

const plain = cents => (cents / 100).toFixed(2);
const percent = bp => `${bp / 100}%`;
const serviceDays = 28; // of every account that is sold

/** Whole cents that may be negative. Empty means none. */
export function parseSigned(text) {
  const t = String(text).trim();
  if (!t) return 0;
  const n = parseYuan(t.replace(/^[-+]/, ''));
  return t.startsWith('-') ? -n : n;
}

/** Basis points from a percentage with at most two decimals, or NaN. */
export const parsePercent = text => parseYuan(text);

export function productPayload(v, current) {
  const price = parseYuan(v.price), rebate = v.rebate.trim() === '' ? -1 : parsePercent(v.rebate);
  if (!v.name.trim()) throw new Error('请填写商品名称');
  if (!(price >= 1)) throw new Error('请填写价格，最多两位小数');
  if (!(rebate >= -1 && rebate <= 5000)) throw new Error('返利比例须在 0% 至 50% 之间');
  const card = v.effect !== 'manual', max = Number(v.max || 0), sort = Number(v.sort || 0);
  if (![max, sort].every(Number.isInteger) || max < 0) throw new Error('限购和排序须为整数');
  return { id: current?.id || '', version: current?.version || 0, name: v.name.trim(), description: v.description.trim(), price, effect: v.effect,
    plan: card ? v.plan : '', days: card ? serviceDays : 0, rebateBp: rebate, maxPerUser: max, allowQueue: v.effect === 'exclusive' && v.allowQueue,
    listed: v.listed, sort, keepOldPrice: !!current && price > current.price && v.keepOldPrice };
}

const moment = sec => esc(fmtDateTime(new Date(sec * 1000).toISOString()).slice(5));
/** Why an account that was closed is not covered: what the user confirmed, and did after that. */
export function exclusionHTML(x) {
  if (!x) return '';
  const line = (name, value) => `<div><dt>${name}</dt><dd>${value}</dd></div>`;
  return `<section class="shop-out"><strong><span class="dot ${x.liftedAt ? 'dot--offline' : 'dot--revoked'}"></span>${x.liftedAt ? `${moment(x.liftedAt)} 改为按售后处理` : '被封，不在质保内'}</strong><dl class="shop-sum">${line('被封', moment(x.closedAt))}${line('确认继续使用', `${moment(x.waivedAt)}，${esc(x.device)}`)}
    ${line('确认时', [x.waivedIp && `<span class="mono">${esc(x.waivedIp)}</span>`, `${esc(x.waivedScore)} 分`].filter(Boolean).join('，'))}${line('低分使用', `${moment(x.usedFrom)} 到 ${moment(x.usedTo)}，<span class="mono">${esc(x.usedIp)}</span>，${esc(x.usedScore)} 分`)}${line('当时的提示', esc(x.notice))}</dl></section>`;
}

/** What an administrator can do with an order now. */
export function orderActions(o) {
  // A request stays open when the order ends, somebody still waits for it.
  const answer = [...(o.excluded && o.status === 'active' ? ['cover'] : []), ...(o.help ? ['answer'] : [])];
  if (o.status === 'queued') return o.effect === 'manual' ? ['complete', 'cancel'] : ['cancel'];
  if (forCard(o) && (o.status === 'active' || o.status === 'aftersale')) return [...answer, ...(o.reissue ? [] : ['reissue']), 'refund'];
  return answer;
}

const actionText = {
  answer: ['回复申请', '已回复', '只回复用户并结束这次售后申请，不更换账号，也不退款。补发或退款会自动结束申请。'],
  cover: ['按售后处理', '已转入售后', '从账号被封时起暂停计时，用户可以等补发或退款。'],
  complete: ['标记完成', '已完成', '确认人工服务已经处理完毕。'],
  cancel: ['取消并退款', '订单已取消，金额已退回余额', '付款金额全额退回用户余额。'],
  reissue: ['补发新卡', '已转入补发', '收回当前的卡，按剩余时间补发一张新卡。没有库存时排在队首。'],
  refund: ['退款', '已退回余额', '按剩余时间比例退回用户余额，并收回当前的卡。'],
};
const alertNames = {
  order_help: '用户申请售后', auto_reissue_limit: '自动补发已达上限', product_unlisted: '商品已下架', coupon_twice: '一张优惠券用了两次', gift_guessing: '兑换码被反复尝试', team_payment: '拼团付款没能下单，钱已留在余额',
  account_guessing: '账号被反复尝试登录', totp_guessing: '两步验证码多次输错', passkey_counter: '通行密钥计数异常', admin_key_used: '使用了管理密钥', admin_key_failed: '管理密钥登录失败', signup_burst: '邀请码短时间大量注册', large_adjust: '大额手动加款',
  payment_foreign: '收到其他站点的支付通知', payment_mismatch: '付款与充值单不一致', payment_unknown: '付款找不到充值单', refund_unclear: '退款结果不明确', wallet_mismatch: '钱包与流水不一致',
};
const views = [['overview', '概览'], ['orders', '订单'], ['products', '商品'], ['users', '余额'], ['topups', '充值'], ['entries', '流水'], ['invites', '邀请'], ['groups', '优惠'], ['alerts', '提醒'], ['settings', '设置']];
// Everything that lowers a price shares one tab, which has the name of its first page.
const deals = [['groups', '价格组'], ['levels', '会员'], ['coupons', '优惠券'], ['teams', '拼团'], ['gifts', '礼品码']];
const isDeal = view => deals.some(([id]) => id === view);
const places = views.flatMap(([id]) => id === 'groups' ? deals.map(([id]) => id) : [id]);
const scopes = ['不开放', '只给内测用户', '所有人'];
const orderFilters = [['', '全部'], ['queued', '排队中'], ['active', '使用中'], ['aftersale', '售后中'], ['ended', '已结束'], ['cancelled', '已取消'], ['refunded', '已退款']];

const badge = ([label, tone]) => `<span class="badge badge--${tone}">${esc(label)}</span>`;
const table = (heads, rows, empty = '暂无记录') => rows.length
  ? labelled(`<div class="table-wrap"><table class="list-table"><thead><tr>${heads.map(h => `<th>${h || '<span class="sr-only">操作</span>'}</th>`).join('')}</tr></thead><tbody>${rows.join('')}</tbody></table></div>`)
  : `<div class="empty"><div class="empty__title">${empty}</div></div>`;
const field = (id, label, input, hint = '') => `<div class="field"><label class="field__label" for="${id}">${label}</label>${input}${hint ? `<span class="field__hint">${hint}</span>` : ''}</div>`;
const input = (id, value = '', attrs = '') => `<input class="input" id="${id}" value="${esc(value)}" autocomplete="off" ${attrs}>`;
const button = (attrs, text, cls = '') => `<button type="button" class="btn btn--sm ${cls}" ${attrs}>${text}</button>`;

export function createShopAdmin({ workspace, snapshot, openModal, closeModal, dialogs, toast, changed = () => {} }) {
  const requests = createLatestRequest();
  let view = 'overview', inviteList = 'people', couponList = 'kinds', giftList = 'batches', teamList = 'waiting', data, orderFilter = '', userSearch = '', attention = false, unseen = 0;
  let unread = false; // something was saved, and the page still shows what was there before
  const $ = (sel, root = workspace()) => root?.querySelector(sel);
  const d = sel => document.querySelector(sel);
  const nameOf = id => snapshot()?.tenants?.find(t => t.id === id)?.name || id || '—';

  function show() {
    if (!$('#shop-admin')) {
      workspace().innerHTML = `<div id="shop-admin" class="shop-admin"><div class="segmented sub-nav" id="shop-tabs" role="group" aria-label="商店分类">
        ${views.map(([id, name]) => `<button type="button" class="segmented__item" data-shop-view="${id}">${name}</button>`).join('')}</div><div id="shop-body"></div></div>`;
      $('#shop-admin').onclick = onClick;
      load();
    }
  }

  /** Resolves to true once what the server has is on the page. */
  async function load() {
    const task = requests.next(view), body = $('#shop-body');
    if (!body) return;
    for (const btn of $('#shop-tabs').children) {
      const on = btn.dataset.shopView === (isDeal(view) ? 'groups' : view);
      btn.classList.toggle('is-active', on);
      btn.setAttribute('aria-pressed', String(on));
      if (on) btn.scrollIntoView?.({ block: 'nearest', inline: 'center' });
      if (btn.dataset.shopView === 'alerts') btn.textContent = '提醒' + (unseen ? ` ${unseen}` : '');
    }
    // The old view stays, dimmed and out of reach, until the next one is here.
    if (!body.dataset.view) body.innerHTML = '<div class="empty is-late" role="status">载入中…</div>';
    const from = places.indexOf(body.dataset.view), to = places.indexOf(view);
    const other = from !== to;
    body.inert = unread || other && from >= 0;
    body.classList.toggle('is-stale', other && from >= 0);
    // The rows and their pagination cursor belong to the last applied filter.
    const select = $('#order-filter', body), check = $('#topup-attention', body);
    const applied = select && [...select.options].find(o => o.defaultSelected)?.value;
    const filtering = !other && ((select && applied !== orderFilter) || (check && check.defaultChecked !== attention));
    const pauseRows = paused => {
      for (const el of body.querySelectorAll('.table-wrap, .shop-more')) {
        el.inert = paused;
        el.classList.toggle('is-stale', paused);
      }
    };
    pauseRows(!!filtering);
    const show = (html) => {
      unread = false;
      body.inert = false;
      body.classList.remove('is-stale');
      body.dataset.view = view;
      if (!other) { morph(body, html); return; }
      body.innerHTML = html;
      enter(body, { x: from < 0 ? 0 : 16 * Math.sign(to - from) });
    };
    try {
      const result = await readers[view](task);
      if (!requests.isCurrent(task) || !body.isConnected) return;
      data = result;
      show(drawers[view](result));
      after[view]?.(result);
      return true;
    } catch (err) {
      if (!requests.isCurrent(task) || !body.isConnected || err.status === 401) return;
      if (!other && !unread) {
        if (select) select.value = orderFilter = applied;
        if (check) check.checked = attention = check.defaultChecked;
        pauseRows(false);
        toast(err.message, 'error');
        return;
      }
      show(`<div class="panel empty" role="alert"><p>${esc(err.message)}</p>${button('data-shop-reload', '重试')}</div>`);
    }
  }

  const readers = {
    overview: task => api.shopAdmin('', task),
    products: task => api.shopAdmin('', task),
    settings: task => api.shopAdmin('', task),
    orders: task => api.shopAdmin(`/orders?limit=50&status=${orderFilter}`, task),
    topups: task => api.shopAdmin(`/topups?limit=50${attention ? '&attention=1' : ''}`, task),
    entries: task => api.shopAdmin('/entries?limit=50', task),
    invites: async task => { const [list, groups, goal] = await Promise.all([api.shopAdmin('/invites', task), api.shopAdmin('/groups', task), api.shopAdmin('/goal', task)]); return { ...list, groups: groups.groups, goal }; },
    groups: async task => { const [groups, shop] = await Promise.all([api.shopAdmin('/groups', task), api.shopAdmin('', task)]); return { ...groups, products: shop.products }; },
    levels: task => api.shopAdmin('/levels', task),
    coupons: task => api.shopAdmin('/coupons', task),
    teams: async task => { const [v, list] = await Promise.all([api.shopAdmin('/teams', task), api.shopAdmin(`/teams/list?limit=50&status=${teamList}`, task)]); return { ...v, status: teamList, teams: list.teams }; },
    gifts: async task => { const [v, shop, sold] = await Promise.all([api.shopAdmin('/gifts', task), api.shopAdmin('', task), api.shopAdmin('/gifts/sold?limit=50', task)]); return { ...v, products: shop.products.filter(p => p.effect === 'exclusive'), sold: sold.gifts }; },
    users: async task => { const [list, levels] = await Promise.all([api.shopAdmin('/groups', task), api.shopAdmin('/levels', task)]); return { ...list, levels }; },
    alerts: task => api.alerts(task),
  };

  const actions = (main, more = '') => `<td><div class="row-actions">${main}${more}</div></td>`;
  const orderRow = o => `<tr data-key="${esc(o.id)}"><td><div class="cell-main">${esc(o.tenantName)}</div><div class="cell-sub">${esc([o.groupName, fmtDateTime(o.paidAt)].filter(Boolean).join('，'))}</div></td>
    <td>${esc(o.name)}${o.cardEmail ? `<div class="cell-sub">${esc(o.cardEmail)}</div>` : ''}</td>
    <td><span class="${['danger', 'warn'].includes(orderStatus(o)[1]) || o.help || o.excluded ? 'is-warn' : ''}">${esc(o.help ? '申请售后' : o.excluded ? '被封，不在质保内' : orderStatus(o)[0].replace(' · ', '，'))}</span><div class="cell-sub">${o.help ? esc(o.help) : o.endsAt ? esc(fmtDateTime(o.endsAt)) + ' 到期' : o.renewsAt ? esc(fmtDateTime(o.renewsAt)) + ' 换新账号' : ''}${o.autoReissues ? `，自动补发 ${o.autoReissues} 次` : ''}</div></td>
    <td class="num">${yuan(o.cash + o.bonus)}${o.refundedCash + o.refundedBonus ? `<div class="cell-sub">已退回余额 ${yuan(o.refundedCash + o.refundedBonus)}</div>` : ''}</td>${actions(button(`data-order="${esc(o.id)}"`, '处理', o.help ? 'btn--primary' : ''))}</tr>`;
  const topupRow = t => `<tr data-key="${esc(t.no)}"><td><div class="cell-main">${esc(t.tenantName)}</div><div class="cell-sub">${esc(fmtDateTime(t.createdAt))}</div></td><td class="num">${yuan(t.amount)}</td>
    <td>${esc((topupNames[t.status] || ['待核对'])[0])}${t.purchase ? `<div class="cell-sub">${esc(purchaseNote(t))}</div>` : ''}${t.problem ? `<div class="is-wrong">${esc(t.problem)}</div>` : ''}</td>
    ${actions(t.status === 'refunding' ? button(`data-refund-result="${esc(t.no)}"`, '确认退款结果', 'btn--primary') : '', menu('topup-' + t.no, '更多操作', menuItem(`data-copy="${esc(t.no)}"`, '复制充值单号', { icon: 'i-copy' }) + (t.providerNo ? menuItem(`data-copy="${esc(t.providerNo)}"`, '复制支付单号', { icon: 'i-copy' }) : ''), { head: `充值单 ${esc(t.no)}<br>支付单 ${esc(t.providerNo || '还没有')}` }))}</tr>`;

  const drawers = {
    overview({ overview: o }) {
      const kpi = (label, value, sub = '') => `<div class="kpi-card"><div class="kpi-card__label">${label}</div><div class="kpi-card__value">${value}</div><div class="kpi-card__sub">${sub}</div></div>`;
      const plan = map => ['plus', 'pro'].map(p => `${p === 'plus' ? 'Plus' : 'Pro'} ${map?.[p] || 0}`).join('，');
      return (o.mismatches?.length ? `<div class="banner banner--danger" role="alert"><div class="banner__body">${o.mismatches.length} 个用户的余额和流水对不上，请先暂停商店再核对：${esc(o.mismatches.map(nameOf).join('、'))}</div></div>` : '') +
        `<div class="kpi-grid kpi-grid--shop">${kpi('库存', plan(o.stock), `3 天内换新 ${plan(o.renewals)}`)}${kpi('排队', plan(o.waiting), o.manual ? `人工服务 ${o.manual}` : '')}
          ${kpi('售后中', o.aftersale, [o.help && `${o.help} 个新申请`, o.autoReissued && `24 小时内自动补发 ${o.autoReissued}`].filter(Boolean).join('，'))}${kpi('7 天内到期', o.endingSoon || 0)}
          ${kpi('今天充值', yuan(o.todayTopups), o.topupIssues ? `${o.topupIssues} 笔待核对` : '')}${kpi('今天订单', yuan(o.todayOrders), o.todayRefunds ? `退款 ${yuan(o.todayRefunds)}` : '')}${kpi('用户余额合计', yuan(o.balances))}</div>`;
    },
    settings: ({ settings: s, canTopup }) => `<form id="shop-settings" class="form-stack shop-form" novalidate>
          <label class="checkbox-row"><input type="checkbox" role="switch" id="set-paused" ${s.paused ? 'checked' : ''}><span>暂停商店，停止下单和充值</span></label>
          <label class="checkbox-row"><input type="checkbox" role="switch" id="set-reissue" ${s.autoReissue ? 'checked' : ''}><span>账号被封或掉订阅时自动补发</span></label>
          <div class="form-grid" data-reissue><div class="field"><label class="field__label" for="set-reissue-daily">24 小时最多自动补发</label>${input('set-reissue-daily', s.autoReissueDaily, 'type="number" min="1" max="1000"')}</div></div>
          <div class="form-grid">${field('set-client', '客户端商店', `<select class="select" id="set-client">${[['0', '关闭'], ['1', '只给内测用户'], ['2', '所有人']].map(([v, name]) => `<option value="${v}" ${Number(v) === (s.clientShop || 0) ? 'selected' : ''}>${name}</option>`).join('')}</select>`)}
          <div class="field" data-codes><label class="field__label" for="set-codes">客户端扫码充值</label><select class="select" id="set-codes"><option value="">关闭</option><option value="1" ${s.clientCodes ? 'selected' : ''}>打开</option></select></div></div>
          <div class="form-grid">${field('set-rebate', '返利比例（%）', input('set-rebate', plain(s.rebateBp), 'inputmode="decimal"'))}${field('set-days', '返利到账天数', input('set-days', s.rebateDays, 'type="number" min="0" max="90"'))}
          ${field('set-min', '单笔最低充值（元）', input('set-min', plain(s.topupMin), 'inputmode="decimal"'))}${field('set-max', '单笔最高充值（元）', input('set-max', plain(s.topupMax), 'inputmode="decimal"'))}</div>
          ${canTopup ? '' : '<div class="banner banner--warn"><div class="banner__body">支付通道没有配置，用户不能自己充值</div></div>'}
          <div class="form-error" role="alert" data-error hidden></div><div><button type="submit" class="btn btn--primary">保存设置</button></div></form>`,
    products: ({ products }) => bar(button('data-product=""', '新建商品', 'btn--primary')) + table(['商品', '价格', '库存', '每人限购', '', ''], products.map(p => `<tr data-key="${esc(p.id)}">
        <td><div class="cell-main">${esc(p.name)}</div><div class="cell-sub">${esc(productTerms(p).replaceAll(' · ', '，'))}</div></td><td class="num">${yuan(p.price)}<div class="cell-sub">返利 ${p.rebateBp < 0 ? '默认' : percent(p.rebateBp)}</div></td>
        <td class="num">${p.effect === 'exclusive' ? `${p.stock} 个${p.waiting ? `<div class="cell-sub">${p.waiting} 人排队</div>` : ''}` : '—'}</td><td>${p.maxPerUser || '不限'}</td><td>${p.listed ? '已上架' : '<span class="muted">没有上架</span>'}</td>
        ${actions(button(`data-product="${esc(p.id)}"`, '编辑'), menu('product-' + p.id, `${p.name} 的更多操作`, menuItem(`data-delete-product="${esc(p.id)}"`, '删除', { icon: 'i-trash', danger: true })))}</tr>`), '还没有商品'),
    orders: ({ orders, next }) => bar(`<select class="select" id="order-filter" aria-label="订单状态">${orderFilters.map(([id, name]) => `<option value="${id}" ${id === orderFilter ? 'selected' : ''}>${name}</option>`).join('')}</select>`) +
      table(['用户', '商品', '状态', '实付', ''], orders.map(orderRow)) + more(next),
    topups: ({ topups }) => bar(`<label class="checkbox-row"><input type="checkbox" role="switch" id="topup-attention" ${attention ? 'checked' : ''}><span>只看待核对</span></label>`) + table(['用户', '金额', '状态', ''], topups.map(topupRow)) + more(topups.length === 50 && 50),
    entries: ({ entries }) => `<div id="entry-list">${entriesTable(entries, nameOf)}</div>${more(entries.length === 50 && entries.at(-1).id)}`,
    invites(v) {
      const people = inviteList === 'people';
      return `<div class="tools"><div class="segmented" role="group" aria-label="邀请" data-key="lists">${[['people', '邀请记录'], ['codes', '邀请码']].map(([id, name]) => `<button type="button" class="segmented__item${id === inviteList ? ' is-active' : ''}" aria-pressed="${id === inviteList}" data-key="${id}" data-invite-list="${id}">${name}</button>`).join('')}</div><div class="level-tools" data-key="do">${
        people ? button('data-goal-edit', '奖励设置') : button('data-invite=""', '新建邀请码', 'btn--primary')}</div></div>${people ? inviters(v.goal) : inviteCodes(v)}`;
    },
    groups: ({ groups, products }) => dealBar(button('data-group=""', '新建价格组', 'btn--primary')) + table(['价格组', '成员', '固定价格', ''], groups.map(g => `<tr data-key="${esc(g.id)}"><td class="cell-main">${esc(g.name)}</td><td class="num">${g.members} 人</td>
        <td>${products.filter(p => p.id in g.prices).map(p => `<div>${esc(p.name)} <span class="num">${yuan(g.prices[p.id])}</span></div>`).join('') || '—'}
          ${g.missing?.length ? `<div class="is-warn">续费没有组价：${esc(g.missing.join('、'))}</div>` : ''}</td>
        ${actions(button(`data-group="${esc(g.id)}"`, '编辑'), menu('group-' + g.id, `${g.name} 的更多操作`, menuItem(`data-members="${esc(g.id)}"`, '成员', { icon: 'i-users' }) + menuItem(`data-delete-group="${esc(g.id)}"`, '删除', { icon: 'i-trash', danger: true })))}</tr>`), '还没有价格组'),
    levels: ({ open, levels, products, users }) => dealBar(`<label class="level-scope"><span>开放给</span><select class="select" id="level-scope">${scopes.map((name, i) => `<option value="${i}" ${i === open ? 'selected' : ''}>${name}</option>`).join('')}</select></label>${button('data-levels-edit', '改等级')}`) +
      `<div class="level-cards">${levels.map(l => `<div class="level-card" data-key="${l.rank}">${moon(l.rank, 'moon--lg')}<div class="level-card__name"><div class="cell-main">${esc(l.name)}</div><div class="cell-sub">累计消费 ${yuan(l.spent)}</div></div><strong class="num">${users.filter(u => u.rank === l.rank).length} 人</strong></div>`).join('')}</div>` +
      table(['商品', '普通价', ...levels.map(l => esc(l.name)), '最低成交价', ''], products.map(p => `<tr data-key="${esc(p.id)}"><td class="cell-main">${esc(p.name)}</td><td class="num">${yuan(p.price)}</td>${[...p.prices, p.floor].map(n => `<td class="num">${n ? yuan(n) : '—'}</td>`).join('')}
        ${actions(button(`data-level-prices="${esc(p.id)}"`, '改价'))}</tr>`), '还没有商品'),
    teams({ open, waiting, offers, teams, status }) {
      return dealBar(`<label class="level-scope"><span>开放给</span><select class="select" id="team-scope">${scopes.map((name, i) => `<option value="${i}" ${i === open ? 'selected' : ''}>${name}</option>`).join('')}</select></label>`) +
        table(['商品', '普通价', '拼团价', '成团', '已卖', ''], offers.map(o => `<tr data-key="${esc(o.productId)}"><td class="cell-main">${esc(o.name)}${o.listed ? '' : '<div class="cell-sub">没有上架</div>'}</td><td class="num">${yuan(o.list)}</td>
          <td class="num">${o.active ? yuan(o.price) : '<span class="muted">不拼团</span>'}</td><td>${o.active ? `${o.need} 人，${o.hours} 小时` : '—'}</td>
          <td class="num">${o.sold || o.held || o.total ? `${o.sold}${o.total ? ` / ${o.total}` : ''}${o.held ? `<div class="cell-sub">进行中占 ${o.held}</div>` : ''}` : '—'}</td>${actions(button(`data-team-offer="${esc(o.productId)}"`, '设置'))}</tr>`), '还没有独享商品') +
        `<div class="tools" data-key="lists"><div class="segmented" role="group" aria-label="哪些团">${teamStates.map(([id, name]) => `<button type="button" class="segmented__item${id === status ? ' is-active' : ''}" aria-pressed="${id === status}" data-key="${id}" data-team-list="${id}">${name}${id === 'waiting' && waiting ? ` ${waiting}` : ''}</button>`).join('')}</div></div>` +
        table(['开团', '成员', '状态', '收款', ''], teams.map(teamRow), { waiting: '没有进行中的团', done: '还没有拼成的团', failed: '没有没拼成的团' }[status]) + more(teams.length > 0 && teams.length % 50 === 0 && teams.at(-1).seq);
    },
    gifts({ open, batches, sold, reports = [] }) {
      if (!reports.length && giftList === 'reports') giftList = 'sold';
      const lists = [['batches', '批量生成'], ['sold', '客户买的']], own = giftList === 'batches';
      if (reports.length) lists.push(['reports', '贺卡投诉']);
      return dealBar(`<label class="level-scope"><span>开放给</span><select class="select" id="gift-scope">${scopes.map((name, i) => `<option value="${i}" ${i === open ? 'selected' : ''}>${name}</option>`).join('')}</select></label>`) +
        `<div class="tools" data-key="lists"><div class="segmented" role="group" aria-label="谁的礼品码">${lists.map(([id, name]) => `<button type="button" class="segmented__item${id === giftList ? ' is-active' : ''}" aria-pressed="${id === giftList}" data-key="${id}" data-gift-list="${id}">${name}</button>`).join('')}</div>${own && open ? button('data-gift-new', '生成礼品码', 'btn--primary') : ''}</div>` +
        (own ? table(['备注', '商品', '已兑换', '状态', ''], batches.map(b => `<tr data-key="${esc(b.id)}"><td><div class="cell-main">${esc(b.note || '没有备注')}</div><div class="cell-sub">${esc(fmtDateTime(b.at))}</div></td><td>${esc(b.name)}</td><td class="num">${b.redeemed} / ${b.count}</td>
          <td>${b.disabled ? '<span class="muted">已停用</span>' : b.exported ? '已导出' : '<span class="is-warn">没导出</span>'}</td>${actions(b.readable && !b.exported ? button(`data-gift-export="${esc(b.id)}"`, '导出') : button(`data-gift-batch="${esc(b.id)}"`, '查看'),
            menu('gifts-' + b.id, `${b.note || '这批礼品码'} 的更多操作`, (b.readable ? b.exported ? menuItem(`data-gift-export="${esc(b.id)}"`, '再次导出') : menuItem(`data-gift-batch="${esc(b.id)}"`, '查看') : '') + menuItem(`data-gift-off="${esc(b.id)}"`, b.disabled ? '启用' : '停用', { danger: !b.disabled })))}</tr>`), '还没有礼品码')
        : giftList === 'reports' ? table(['客户', '商品', '状态', '实付', ''], reports.map(giftRow))
        : table(['客户', '商品', '状态', '实付', ''], sold.map(giftRow), '还没有客户买过') + more(sold.length > 0 && sold.length % 50 === 0 && sold.at(-1).seq));
    },
    coupons({ open, sum, kinds, given }) {
      const kpi = (label, value, sub = '') => `<div class="kpi-card"><div class="kpi-card__label">${label}</div><div class="kpi-card__value">${value}</div><div class="kpi-card__sub">${sub}</div></div>`;
      const lists = [['kinds', '活动'], ['given', '发给用户']], byKind = couponList === 'kinds';
      const cut = list => list.length >= 200 ? '<p class="cell-sub">只列出最近 200 张</p>' : '';
      return dealBar(`<label class="level-scope"><span>开放给</span><select class="select" id="coupon-scope">${scopes.map((name, i) => `<option value="${i}" ${i === open ? 'selected' : ''}>${name}</option>`).join('')}</select></label>`) +
        (sum.issued ? `<div class="kpi-grid kpi-grid--shop" data-key="sum">${kpi('发出', `${sum.issued} 张`, `能用的 ${sum.usable}`)}${kpi('用掉', `${sum.used} 张`)}${kpi('减了', yuan(sum.off))}${kpi('用券订单实付', yuan(sum.paid))}</div>` : '') +
        `<div class="tools coupon-tools" data-key="lists"><div class="segmented" role="group" aria-label="怎么发的">${lists.map(([id, name]) => `<button type="button" class="segmented__item${id === couponList ? ' is-active' : ''}" aria-pressed="${id === couponList}" data-key="${id}" data-coupon-list="${id}">${name}</button>`).join('')}</div>${
          byKind ? button('data-coupon-kind=""', '新建活动', 'btn--primary') : button('data-coupon-give=""', '发优惠券', 'btn--primary')}</div>` +
        (byKind ? table(['活动', '怎么发', '领到', '用掉', '减了', '状态', ''], kinds.map(k => `<tr data-key="${esc(k.id)}"><td><div class="cell-main">${esc(k.name)}</div><div class="cell-sub">${esc(couponText(k))}</div></td>
          <td>${esc(wayText(k))}${k.code ? `<div class="cell-sub mono">${esc(k.code)}</div>` : ''}</td><td class="num">${k.issued}${k.total ? ` / ${k.total}` : ''}</td><td class="num">${k.used}</td><td class="num">${yuan(k.off)}</td>
          <td>${!k.active ? '<span class="muted">已停用</span>' : k.total && k.issued >= k.total ? '<span class="muted">领完了</span>' : open ? '发放中' : '<span class="muted">没有开放</span>'}</td>
          ${actions(button(`data-coupon-look="${esc(k.id)}"`, '查看'), k.active ? menu('coupon-' + k.id, `${k.name} 的更多操作`, (k.code ? menuItem(`data-copy="${esc(k.code)}"`, '复制口令') : '') + menuItem(`data-coupon-kind="${esc(k.id)}"`, '编辑') + menuItem(`data-coupon-stop="${esc(k.id)}"`, '停用', { danger: true })) : '')}</tr>`), '还没有活动')
          : table(['用户', '优惠券', '写给客户的话', '状态', ''], given.map(c => `<tr data-key="${esc(c.id)}"><td><div class="cell-main">${esc(c.user)}</div><div class="cell-sub">${esc(fmtDateTime(c.createdAt))}</div></td>
          <td>${esc(couponText(c))}</td><td class="cell-note">${esc(c.message || '—')}</td><td>${couponState(c)}<div class="cell-sub">${esc(c.order || (c.state === 'open' ? untilText(c.expiresAt, Date.now()) : ''))}</div></td>
          ${actions(c.state === 'open' ? button(`data-coupon-take="${esc(c.id)}"`, '收回') : '')}</tr>`), '还没有单独发过') + cut(given));
    },
    users({ users, groups, levels }) {
      const level = (id) => {
        const u = levels?.users?.find(u => u.id === id), l = levels?.levels?.find(l => l.rank === u?.rank);
        return u ? `${l ? `<span class="level-name">${moon(l.rank)}${esc(l.name)}</span>` : '—'}<div class="cell-sub">消费 ${yuan(u.spent)}</div>` : '—';
      };
      const q = userSearch.toLowerCase(), list = users.filter(u => !q || `${u.name} ${u.id} ${u.inviteCode || ''}`.toLowerCase().includes(q));
      return bar(`<input class="input input--search" id="shop-user-search" type="search" aria-label="搜索用户或邀请码" placeholder="搜索用户或邀请码" value="${esc(userSearch)}">`) + table(['用户', '充值余额', '返利余额', '会员等级', '价格组', '邀请来源', ''], list.map(u => `<tr data-key="${esc(u.id)}"><td><div class="cell-main">${esc(u.name)}</div><div class="cell-sub">${esc(fmtDate(u.createdAt))} 开通</div></td>
        <td class="num">${yuan(u.cash)}</td><td class="num">${yuan(u.bonus)}</td><td>${level(u.id)}</td><td>${esc(groups.find(g => g.id === u.group)?.name || '—')}</td>
        <td>${u.inviteCode ? `${esc(u.invitedBy ? nameOf(u.invitedBy) : '官方')}<div class="cell-sub mono">${esc(u.inviteCode)}</div>` : '—'}</td>
        ${actions(button(`data-adjust="${esc(u.id)}"`, '调整余额'), menu('wallet-' + u.id, `${u.name} 的更多操作`, menuItem(`data-ledger="${esc(u.id)}"`, '看流水', { icon: 'i-log' }) + menuItem(`data-user-level="${esc(u.id)}"`, '会员等级', { icon: 'i-users' }) + menuItem(`data-coupon-give="${esc(u.id)}"`, '发优惠券', { icon: 'i-plus' })))}</tr>`), '没有匹配的用户');
    },
    alerts: ({ alerts }) => (alerts.some(a => !a.seen) ? bar(button('data-alerts-seen', '全部标为已读')) : '') + table(['提醒', '对象', '说明', '次数', '最近一次'], alerts.map(a => `<tr data-key="${esc(a.id)}"><td class="cell-main">${a.seen ? '' : '<span class="dot dot--revoked"></span> '}${esc(alertNames[a.kind] || a.kind)}</td>
        <td>${esc(snapshot()?.tenants?.find(t => t.id === a.subject)?.name || '—')}</td><td class="cell-note">${esc(a.detail)}${a.subject ? `<details class="raw"><summary>编号</summary><code>${esc(a.subject)}</code></details>` : ''}</td><td class="num">${a.count}</td><td class="num">${esc(fmtDateTime(a.lastAt))}</td></tr>`), '没有提醒'),
  };
  const inviteCodes = ({ invites, groups }) => table(['邀请码', '归属', '已用', '有效期', '价格组', ''], invites.map(v => `<tr data-key="${esc(v.code)}">
      <td><div class="cell-main mono">${esc(v.code)}</div>${v.status === 'active' ? '' : `<div class="cell-sub">${{ disabled: '已停用', replaced: '已更换' }[v.status] || '未知'}</div>`}</td><td>${esc(v.owner || '官方')}<div class="cell-sub">${esc(v.note || '')}</div></td><td class="num">${v.used}${v.maxUses ? ` / ${v.maxUses}` : ''}</td>
      <td>${v.expiresAt ? esc(fmtDateTime(v.expiresAt)) : '长期'}</td><td>${esc(groups.find(g => g.id === v.priceGroup)?.name || '—')}</td>
      ${actions(button(`data-copy="${esc(v.code)}"`, '复制') + (v.status === 'replaced' ? '' : button(`data-invite="${esc(v.code)}"`, '编辑')))}</tr>`), '还没有邀请码，新用户现在无法注册');
  const inviters = ({ sum, users }) => {
    const kpi = (label, value, sub = '') => `<div class="kpi-card"><div class="kpi-card__label">${label}</div><div class="kpi-card__value">${value}</div><div class="kpi-card__sub">${sub}</div></div>`;
    return (users.length || sum.rebates || sum.rewards ? `<div class="kpi-grid kpi-grid--shop" data-key="sum">${kpi('已计入的好友', sum.counted, `注册 ${sum.joined}${sum.waiting ? `，待计入 ${sum.waiting}` : ''}`)}${kpi('已发奖励', yuan(sum.rewards), sum.paid ? `${sum.paid} 人拿到` : '')}${kpi('已发返利', yuan(sum.rebates))}${kpi('好友实付', yuan(sum.spent))}</div>` : '') +
      table(['用户', '注册', '已计入', '下一档', '奖励', '返利', '好友实付'], users.map(u => `<tr data-key="${esc(u.id)}"><td class="cell-main">${esc(u.name)}</td><td class="num">${u.joined}</td><td class="num">${u.counted}${u.waiting ? `<div class="cell-sub">待计入 ${u.waiting}</div>` : ''}</td>
      <td>${u.next ? `满 ${u.next.need} 位，还差 ${u.next.need - u.counted} 位` : '—'}</td><td class="num">${yuan(u.rewards)}</td><td class="num">${yuan(u.rebates)}</td><td class="num">${yuan(u.spent)}</td></tr>`), '还没有人邀请到好友') + (users.length >= 200 ? '<p class="cell-sub">只列出前 200 人</p>' : '');
  };
  const teamStates = [['waiting', '进行中'], ['done', '拼成'], ['failed', '没拼成']];
  const teamRow = t => `<tr data-key="${esc(t.id)}"><td><div class="cell-main">${esc(t.name)}</div><div class="cell-sub">${esc(fmtDateTime(t.at))}</div></td>
    <td>${t.people.map(esc).join('、') || '—'}<div class="cell-sub">${[`${t.people.length} / ${t.need} 人`, t.signups && `链接新注册 ${t.signups} 人`].filter(Boolean).join('，')}</div></td>
    <td>${t.status === 'waiting' ? `${esc(fmtDateTime(t.endsAt))} 截止` : t.status === 'done' ? '拼成' : { left: '都退出了', ended: '管理员结束' }[t.reason] || '到期没凑够'}</td>
    <td class="num">${yuan(t.paid)}${t.status === 'failed' && t.paid ? '<div class="cell-sub">已退回余额</div>' : ''}</td>${actions(t.status === 'waiting' ? button(`data-team-end="${esc(t.id)}"`, '结束并退款') : '')}</tr>`;
  const giftRow = g => `<tr data-key="${esc(g.id)}"><td><div class="cell-main">${esc(g.buyer)}</div><div class="cell-sub">${esc(fmtDateTime(g.at))}</div></td><td>${esc(g.name)}<div class="cell-sub">尾号 <span class="mono">${esc(g.tail)}</span></div></td>
    <td>${esc(giftStates[g.status] || '待核对')}${g.user ? `<div class="cell-sub">${esc(g.user)}</div>` : ''}</td><td class="num">${yuan(g.price)}${g.refunded ? `<div class="cell-sub">已退回余额 ${yuan(g.refunded)}</div>` : ''}</td>${actions(giftList === 'reports' ? button(`data-card-review="${esc(g.id)}"`, '查看贺卡') : g.status === 'open' ? button(`data-gift-return="${esc(g.id)}"`, '退回余额') : '')}</tr>`;
  const couponState = c => ({ open: '没用', used: '用掉了' })[c.state] || `<span class="muted">${c.state === 'taken' ? '收回了' : '过期了'}</span>`;
  const bar = html => `<div class="tools tools--end">${html}</div>`;
  const dealBar = html => `<div class="tools"><div class="segmented" role="group" aria-label="优惠" data-key="deals">${deals.map(([id, name]) => `<button type="button" class="segmented__item${id === view ? ' is-active' : ''}" aria-pressed="${id === view}" data-key="${id}" data-shop-view="${id}">${name}</button>`).join('')}</div><div class="level-tools" data-key="do">${html}</div></div>`;
  const more = next => next ? `<div class="shop-more">${button(`data-more="${next}"`, '更多')}</div>` : '';

  const after = {
    settings() {
      const form = $('#shop-settings'), error = $('[data-error]', form), btn = $('[type="submit"]', form);
      const daily = $('[data-reissue]', form), reissue = $('#set-reissue');
      (reissue.onchange = () => { daily.hidden = !reissue.checked; })();
      const client = $('#set-client'), codes = $('[data-codes]', form);
      (client.onchange = () => { codes.hidden = client.value === '0'; })();
      form.onsubmit = async (event) => {
        event.preventDefault();
        if (btn.disabled) return;
        const body = { paused: $('#set-paused').checked, rebateBp: parsePercent($('#set-rebate').value), rebateDays: Number($('#set-days').value), topupMin: parseYuan($('#set-min').value), topupMax: parseYuan($('#set-max').value),
          autoReissue: reissue.checked, autoReissueDaily: Number($('#set-reissue-daily').value), clientShop: Number(client.value), clientCodes: !!$('#set-codes').value };
        error.textContent = Object.values(body).some(Number.isNaN) ? '请检查数字，金额和比例最多两位小数' : '';
        error.hidden = !error.textContent;
        if (error.textContent) return;
        setBusy(btn, true, '保存中…');
        try {
          await api.shopChange('PUT', '/settings', body);
          toast('设置已保存', 'success');
          setBusy(btn, false);
          if (form.isConnected) load();
        } catch (err) {
          if (!form.isConnected) return;
          setBusy(btn, false);
          error.textContent = err.message;
          error.hidden = false;
        }
      };
    },
    orders() { $('#order-filter').onchange = (e) => { orderFilter = e.target.value; load(); }; },
    topups() { $('#topup-attention').onchange = (e) => { attention = e.target.checked; load(); }; },
    levels(result) {
      const scope = $('#level-scope');
      scope.onchange = () => { const to = Number(scope.value); scope.value = result.open; openLevels(result, to); };
    },
    teams(result) {
      const scope = $('#team-scope');
      scope.onchange = () => { const to = Number(scope.value); scope.value = result.open; openTeams(result, to); };
    },
    gifts(result) {
      const scope = $('#gift-scope');
      scope.onchange = () => { const to = Number(scope.value); scope.value = result.open; openGifts(result, to); };
    },
    coupons(result) {
      const scope = $('#coupon-scope');
      scope.onchange = () => { const to = Number(scope.value); scope.value = result.open; openCoupons(result, to); };
    },
    users(result) {
      const search = $('#shop-user-search');
      search.oninput = () => {
        userSearch = search.value;
        morph($('#shop-body'), drawers.users(result));
      };
    },
    alerts({ alerts }) { unseen = alerts.filter(a => !a.seen).length; publish(); },
  };

  // --- Dialogs ---

  /** build returns the request body, or throws what is wrong with the form. refused is
   * called when the form is there again because the server did not want it. */
  function edit(title, bodyHTML, { confirm = '保存', danger = false, message, build = () => ({}), send, ready, done, refused, repeatable = false }) {
    openModal(title, `<form id="shop-edit" class="form-stack" novalidate>${bodyHTML}<div class="form-error" role="alert" data-error hidden></div></form>`,
      `<button type="button" class="btn" data-modal-cancel>取消</button><button type="submit" form="shop-edit" class="btn ${danger ? 'btn--danger' : 'btn--primary'}">${confirm}</button>`);
    const form = d('#shop-edit');
    if (!form) return;
    ready?.(form);
    form.onsubmit = async (event) => {
      event.preventDefault();
      const error = $('[data-error]', form);
      let body;
      error.hidden = true;
      try { body = build(form); } catch (err) { error.textContent = err.message; error.hidden = false; return; }
      let result;
      const attempt = async () => { result = await send(body); };
      await dialogs.runPending(attempt, repeatable ? { verify: async task => {
        // Repeat with the original number only until the adjustment is confirmed.
        if (result === undefined) {
          try { await attempt(); } catch (err) {
            return { adopted: err.status >= 400 && err.status < 500 && err.status !== 408, committed: false };
          }
        }
        if (!dialogs.isCurrent(task) || !await load()) return;
        if (dialogs.isCurrent(task)) changed();
        return { adopted: true, committed: true };
      } } : { verify: async () => {
        // Only a list read after the request tells what became of it.
        const adopted = await ($('#shop-admin') ? load() : changed()) === true;
        if (adopted) toast('列表已更新，请核对后再决定是否重试', '');
        return { adopted, committed: true };
      } });
      if (result === undefined) { refused?.(); return; }
      const text = typeof message === 'function' ? message(result) : message;
      if (text) toast(text, 'success');
      unread = !!$('#shop-body');
      const focused = document.activeElement;
      load().then(() => { if (focused?.isConnected && document.activeElement === document.body) focused.focus(); });
      changed();
      done?.(body);
      return result;
    };
  }
  const value = (form, id) => form.querySelector('#' + id).value;
  const checked = (form, id) => form.querySelector('#' + id).checked;

  function editProduct(p) {
    edit(p ? '编辑商品' : '新建商品', `${field('p-name', '名称', input('p-name', p?.name, 'maxlength="60"'))}
      ${field('p-text', '说明', `<textarea class="textarea" id="p-text" maxlength="2000">${esc(p?.description || '')}</textarea>`, '用户在商店里会看到')}
      <div class="form-grid">${field('p-effect', '类型', `<select class="select" id="p-effect" ${p ? 'disabled' : ''}>${Object.entries(effects).map(([id, name]) => `<option value="${id}" ${p?.effect === id ? 'selected' : ''}>${name}</option>`).join('')}</select>`)}
        ${field('p-price', '价格（元）', input('p-price', p ? plain(p.price) : '', 'inputmode="decimal"'))}
        <div class="field" data-card><label class="field__label" for="p-plan">套餐</label><select class="select" id="p-plan"><option value="plus">Plus</option><option value="pro" ${p?.plan === 'pro' ? 'selected' : ''}>Pro</option></select></div>
        ${field('p-rebate', '返利比例（%）', input('p-rebate', p && p.rebateBp >= 0 ? plain(p.rebateBp) : '', 'inputmode="decimal" placeholder="留空用默认值"'))}
        ${field('p-max', '每人限购', input('p-max', p?.maxPerUser || 0, 'type="number" min="0"'), '0 为不限')}${field('p-sort', '排序', input('p-sort', p?.sort || 0, 'type="number"'), '小的在前')}</div>
      <label class="checkbox-row" data-queue><input type="checkbox" role="switch" id="p-queue" ${!p || p.allowQueue ? 'checked' : ''}><span>无货时允许付款排队</span></label>
      <label class="checkbox-row"><input type="checkbox" role="switch" id="p-listed" ${p?.listed ? 'checked' : ''}><span>上架</span></label>
      <label class="checkbox-row" id="p-keep-row" hidden><input type="checkbox" role="switch" id="p-keep" checked><span>现有用户保留原价</span></label>`, {
      message: '商品已保存', send: body => api.shopChange('POST', '/products', body),
      // Prices of levels are fixed, so they stay where they were.
      done: body => { if (p && body.price !== p.price) checkLevelPrices(p.id); },
      ready(form) {
        const sync = () => {
          const effect = value(form, 'p-effect');
          for (const el of form.querySelectorAll('[data-card]')) el.hidden = effect === 'manual';
          form.querySelector('[data-queue]').hidden = effect !== 'exclusive';
          form.querySelector('#p-keep-row').hidden = !p || !(parseYuan(value(form, 'p-price')) > p.price);
        };
        form.oninput = sync;
        sync();
      },
      build: form => productPayload({ name: value(form, 'p-name'), description: value(form, 'p-text'), effect: value(form, 'p-effect'), price: value(form, 'p-price'), plan: value(form, 'p-plan'),
        rebate: value(form, 'p-rebate'), max: value(form, 'p-max'), sort: value(form, 'p-sort'), allowQueue: checked(form, 'p-queue'), listed: checked(form, 'p-listed'), keepOldPrice: checked(form, 'p-keep') }, p),
    });
  }

  // --- Levels ---

  function openLevels({ open: from, cheaper, version }, open) {
    edit(open === 2 ? '开放给所有人' : open === 1 ? '只开放给内测用户' : '关闭会员等级', `<p>${reachText(from, open, cheaper)}</p>`, {
      confirm: open > from ? '开放' : open ? '改为内测' : '关闭', message: '已保存', send: () => api.shopChange('PUT', '/levels/open', { open, version }),
    });
  }

  function editLevels({ levels, users, version }) {
    const read = form => levels.map(l => ({ rank: l.rank, name: value(form, 'l-name-' + l.rank).trim(), spent: parseYuan(value(form, 'l-spent-' + l.rank)) }));
    edit('改等级', `${levels.map(l => `<div class="level-row">${moon(l.rank, 'moon--lg')}${field('l-name-' + l.rank, '名称', input('l-name-' + l.rank, l.name, 'maxlength="8"'))}${field('l-spent-' + l.rank, '累计消费（元）', input('l-spent-' + l.rank, plain(l.spent), 'inputmode="decimal"'))}</div>`).join('')}
      <label class="checkbox-row" id="l-keep-row" hidden><input type="checkbox" role="switch" id="l-keep" checked><span></span></label>`, {
      message: '等级已保存', send: body => api.shopChange('PUT', '/levels', body),
      ready(form) {
        const row = form.querySelector('#l-keep-row');
        form.oninput = () => {
          const n = losing(read(form), users);
          row.hidden = !n;
          row.lastElementChild.textContent = `${n} 位用户保留现在的等级`;
        };
      },
      build(form) {
        const list = read(form);
        for (const [i, l] of list.entries()) {
          if (!l.name) throw new Error('请填写名称');
          if (!(l.spent >= 1)) throw new Error('累计消费最多两位小数，且须大于 0');
          if (i && l.spent <= list[i - 1].spent) throw new Error(`${l.name}的累计消费须高于${list[i - 1].name}`);
        }
        return { levels: list, version, keep: checked(form, 'l-keep') };
      },
    });
  }

  const shares = [97, 94, 90]; // percent, only to fill in fixed prices
  function editLevelPrices(p, { levels, version }) {
    const cell = l => 'lp-' + l.rank;
    edit('会员价 · ' + p.name, `<dl class="shop-sum"><div><dt>普通价</dt><dd class="num">${yuan(p.price)}</dd></div></dl>
      <div class="form-grid form-grid--3">${levels.map((l, i) => field(cell(l), `${esc(l.name)}（元）`, input(cell(l), p.prices[i] ? plain(p.prices[i]) : '', 'inputmode="decimal" placeholder="没有"'))).join('')}</div>
      <div>${button('data-fill', `按 ${shares.join('、')} 折填`)}</div>${field('lp-floor', '最低成交价（元）', input('lp-floor', p.floor ? plain(p.floor) : '', 'inputmode="decimal" placeholder="不设"'))}`, {
      message: '会员价已保存', send: body => api.shopChange('PUT', '/levels/products/' + encodeURIComponent(p.id), body),
      ready(form) {
        form.querySelector('[data-fill]').onclick = () => {
          const floor = parseYuan(value(form, 'lp-floor')) || 0;
          form.querySelector('[data-error]').hidden = true;
          for (const [i, l] of levels.entries()) form.querySelector('#' + cell(l)).value = plain(discounted(p.price, shares[i], Math.min(floor, p.price)));
        };
      },
      build(form) {
        const money = id => value(form, id).trim() ? parseYuan(value(form, id)) : 0, prices = levels.map(l => money(cell(l))), floor = money('lp-floor');
        if ([...prices, floor].some(Number.isNaN)) throw new Error('价格最多两位小数');
        if (floor > p.price) throw new Error(`最低成交价不能高于普通价 ${yuan(p.price)}`);
        let last = ['普通', p.price];
        for (const [i, n] of prices.entries()) {
          if (!n) continue;
          if (n > last[1]) throw new Error(`${levels[i].name}价不能高于${last[0]}价 ${yuan(last[1])}`);
          if (n < floor) throw new Error(`${levels[i].name}价低于最低成交价 ${yuan(floor)}`);
          last = [levels[i].name, n];
        }
        return { version: p.version, prices, floor, levels: version };
      },
    });
  }

  /** The normal price has changed: the others may have to follow. */
  async function checkLevelPrices(id) {
    let all;
    try { all = await api.shopAdmin('/levels'); } catch { return; }
    const p = all.products.find(x => x.id === id);
    if (p && (p.floor || p.prices.some(Boolean)) && !dialogs.instanceId) editLevelPrices(p, all);
  }

  // --- Coupons ---

  function openCoupons({ open: from, version, kinds, sum, unfloored }, open) {
    const auto = kinds.filter(k => k.active && k.way !== 'code').map(k => k.name);
    const text = open > from ? `${auto.length ? `开始自动发${auto.join('、')}，只算以后发生的。` : ''}${sum.usable ? `已经发出的 ${sum.usable} 张可以用了。` : ''}`
      : open ? '其他人的券暂时不能用，有效期照走。' : '已经发出的券暂时不能用，有效期照走。已经打开的付款页照常成交。';
    edit(open === 2 ? '开放给所有人' : open === 1 ? '只开放给内测用户' : '关闭优惠券', `${text ? `<p>${esc(text)}</p>` : ''}${open > from && unfloored.length ? `<p class="is-warn">没有最低成交价，用券后可能只剩 1 分：${esc(unfloored.join('、'))}</p>` : ''}`, {
      confirm: open > from ? '开放' : open ? '改为内测' : '关闭', message: '已保存', send: () => api.shopChange('PUT', '/coupons/open', { open, version }),
    });
  }

  const unit = (id, value, after) => `<span class="unit">${input(id, value, 'inputmode="decimal"')}<span aria-hidden="true">${after}</span></span>`;
  const only = (products, chosen = []) => `<fieldset class="fieldset-plain coupon-only" id="c-only"><legend class="field__label">适用商品</legend>
    <div class="segmented segmented--fill">${[['1', '全部商品', !chosen.length], ['', '选几个', !!chosen.length]].map(([v, name, on]) => `<label class="segmented__item${on ? ' is-active' : ''}"><input type="radio" name="c-all" value="${v}" ${on ? 'checked' : ''}>${name}</label>`).join('')}</div>
    <div class="shop-members" ${chosen.length ? '' : 'hidden'}>${products.map(p => `<label class="checkbox-row"><input type="checkbox" value="${esc(p.id)}" ${chosen.some(x => x.id === p.id) ? 'checked' : ''}><span>${esc(p.name)}</span></label>`).join('')}</div></fieldset>`;
  /** What all coupons have. Every product or some has to be said, never guessed. */
  function couponTerms(form) {
    const money = id => parseYuan(value(form, id)), whole = id => /^\d{1,6}$/.test(value(form, id).trim()) ? Number(value(form, id)) : NaN;
    const all = !!form.querySelector('[name="c-all"]:checked').value, products = all ? [] : [...form.querySelectorAll('#c-only [type="checkbox"]:checked')].map(el => el.value);
    const terms = { amount: money('c-amount'), min: money('c-min'), days: whole('c-days'), all, ...(!all && { products }) };
    if (!(terms.amount >= 1)) throw new Error('请填写减多少，最多两位小数');
    if (Number.isNaN(terms.min)) throw new Error('请填写满多少可用，不限就填 0');
    if (!(terms.days >= 1)) throw new Error('请填写有效期');
    if (!all && !products.length) throw new Error('请选择适用的商品');
    return { terms, whole };
  }
  /** Says while typing whose coupon would take off less, users for these only. */
  function watchLimits(form, users) {
    const reads = createLatestRequest();
    let timer;
    const look = () => {
      clearTimeout(timer);
      reads.abort();
      timer = setTimeout(async () => {
        const line = form.querySelector('#c-limit');
        let terms;
        try { ({ terms } = couponTerms(form)); } catch { line.hidden = true; return; }
        const { days, ...rest } = terms, chosen = users?.(), task = reads.next('limits');
        if (chosen && !chosen.length) { line.hidden = true; return; }
        try {
          const v = await api.shopChange('POST', '/coupons/limits', { ...rest, ...(chosen && { users: chosen }) });
          if (!reads.isCurrent(task) || !form.isConnected) return;
          line.textContent = limitText(v, chosen?.length === 1 || v.users === 1);
          line.hidden = !line.textContent;
        } catch { /* it is only a hint, the server keeps to the lowest price anyway */ }
      }, 300);
    };
    form.addEventListener('input', () => {
      for (const el of form.querySelectorAll('[name="c-all"]')) el.parentElement.classList.toggle('is-active', el.checked);
      form.querySelector('#c-only .shop-members').hidden = !!form.querySelector('[name="c-all"]:checked').value;
      look();
    });
    look();
    return look;
  }
  const sums = (amount, min, days) => `<div class="form-grid form-grid--3">${field('c-amount', '减', unit('c-amount', amount, '元'))}${field('c-min', '满多少可用', unit('c-min', min, '元'))}${field('c-days', '有效期', unit('c-days', days, '天'))}</div><p class="is-warn coupon-limit" id="c-limit" role="status" hidden></p>`;
  // The numbers that belong to one way only.
  const extras = {
    code: v => `<div class="form-grid">${field('c-total', '总共几张', unit('c-total', v.total, '张'))}${field('c-perUser', '每人几张', unit('c-perUser', v.perUser, '张'))}</div>`,
    signup: () => '',
    lapsed: v => `<div class="form-grid">${field('c-after', '到期后几天还没续', unit('c-after', v.after, '天'))}${field('c-again', '同一个人隔多久再发', unit('c-again', v.again, '天'))}</div>`,
    days: v => field('c-every', '每用满', unit('c-every', v.every, '天')),
  };
  const extraKeys = { code: ['total', 'perUser'], signup: [], lapsed: ['after', 'again'], days: ['every'] };

  function editCoupons(k, { version, products, kinds }) {
    const short = cents => String(cents / 100), taken = way => way !== 'code' && kinds.some(x => x.active && x.way === way);
    const first = Object.keys(wayNames).find(way => !taken(way));
    const fill = (way, v) => `${field('c-name', '名称', input('c-name', v.name, 'maxlength="20"'))}${way === 'code' && !k ? field('c-code', '口令', input('c-code', '', 'maxlength="30" placeholder="例如 NEWYEAR"'), '4 至 20 个字母、数字或汉字') : ''}${extras[way](v)}${sums(v.amount, v.min, v.days)}`;
    edit(k ? '编辑活动' : '新建活动', `${k ? `<p class="cell-sub">${esc(wayText(k))}${k.code ? `，<span class="mono">${esc(k.code)}</span>` : ''}</p>` : field('c-way', '怎么发', `<select class="select" id="c-way">${Object.entries(wayNames).map(([id, name]) => `<option value="${id}" ${taken(id) ? 'disabled' : id === first ? 'selected' : ''}>${name}${taken(id) ? '（已经有了）' : ''}</option>`).join('')}</select>`)}
      <div class="form-stack" id="c-fields">${fill(k?.way || first, k ? { ...k, amount: short(k.amount), min: short(k.min) } : presets[first])}</div>${only(products, k?.products)}`, {
      confirm: k ? '保存' : '开始发放', message: k ? '活动已保存' : '活动已开始',
      send: body => k ? api.shopChange('PUT', '/coupons/kinds/' + encodeURIComponent(k.id), body) : api.shopChange('POST', '/coupons/kinds', body),
      ready(form) {
        const way = form.querySelector('#c-way'), look = watchLimits(form);
        if (way) way.onchange = () => { form.querySelector('#c-fields').innerHTML = fill(way.value, presets[way.value]); look(); };
      },
      build(form) {
        const way = k?.way || value(form, 'c-way'), name = value(form, 'c-name').trim(), { terms, whole } = couponTerms(form);
        if (!name) throw new Error('请填写名称');
        const more = Object.fromEntries(extraKeys[way].map(key => [key, whole('c-' + key)]));
        if (Object.values(more).some(n => !(n >= 1))) throw new Error('天数和张数须为大于 0 的整数');
        if (!k && way === 'code' && !value(form, 'c-code').trim()) throw new Error('请填写口令');
        return { ...(!k && { way }), ...(!k && way === 'code' && { code: value(form, 'c-code') }), name, ...terms, ...more, version };
      },
    });
  }

  async function giveCoupons(id) {
    let all = data;
    if (id) {
      try { all = await api.shopAdmin('/coupons'); } catch (err) { if (err.status !== 401) toast(err.message, 'error'); return; }
    }
    const people = all.users.filter(u => u.open), chosen = new Set(people.filter(u => u.id === id).map(u => u.id)), idem = newIdem();
    if (id && !chosen.size) { toast(`优惠券没有对${nameOf(id)}开放`, 'error'); return; }
    if (!people.length) { toast('请先开放优惠券', 'error'); return; }
    edit('发优惠券', `<div class="field"><label class="field__label" for="c-find">发给</label><div class="picked" id="c-picked"></div>
        <input class="input" id="c-find" type="search" placeholder="搜索用户" autocomplete="off"><div class="shop-members" id="c-found" hidden></div></div>
      ${field('c-word', '写给客户的话', input('c-word', '', 'maxlength="60" placeholder="例如：周二断线耽误你了，抱歉"'))}${sums('5', '0', '30')}${only(all.products)}`, {
      confirm: '发出', message: '已发出', repeatable: true, send: body => api.shopChange('POST', '/coupons/give', body),
      ready(form) {
        const find = form.querySelector('#c-find'), found = form.querySelector('#c-found'), picked = form.querySelector('#c-picked'), ok = d('[form="shop-edit"][type="submit"]');
        const look = watchLimits(form, () => [...chosen]);
        const draw = () => {
          const q = find.value.trim().toLowerCase(), hits = q ? people.filter(u => !chosen.has(u.id) && u.name.toLowerCase().includes(q)).slice(0, 20) : [];
          picked.innerHTML = people.filter(u => chosen.has(u.id)).map(u => `<button type="button" class="chip" data-drop="${esc(u.id)}" aria-label="不发给 ${esc(u.name)}">${esc(u.name)}<svg class="icon" aria-hidden="true"><use href="#i-close"></use></svg></button>`).join('');
          found.hidden = !q;
          found.innerHTML = hits.map(u => `<button type="button" class="pick" data-pick="${esc(u.id)}">${esc(u.name)}</button>`).join('') || '<p class="muted">没有这个用户</p>';
          ok.textContent = chosen.size > 1 ? `发给 ${chosen.size} 人` : '发出';
        };
        form.addEventListener('click', (event) => {
          const { pick, drop } = event.target.closest('[data-pick], [data-drop]')?.dataset || {};
          if (!pick && !drop) return;
          if (pick) { chosen.add(pick); find.value = ''; } else chosen.delete(drop);
          draw();
          look();
          find.focus();
        });
        find.addEventListener('input', draw);
        find.addEventListener('keydown', (event) => { if (event.key === 'Enter') { event.preventDefault(); found.querySelector('[data-pick]')?.click(); } });
        draw();
      },
      build(form) {
        const { terms } = couponTerms(form);
        if (!chosen.size) throw new Error('请选择用户');
        return { users: [...chosen], message: value(form, 'c-word').trim(), ...terms, idem, version: all.version };
      },
    });
  }

  function stopCoupons(k, { version }) {
    edit('停用活动', `<p>停用「${esc(k.name)}」后不再发新的，已经领到的还能用。</p>${k.usable ? `<label class="checkbox-row"><input type="checkbox" id="c-take"><span>同时收回没用的 ${k.usable} 张</span></label>` : ''}`, {
      confirm: '停用', danger: true, message: '活动已停用', build: form => ({ take: !!form.querySelector('#c-take')?.checked, version }),
      send: body => api.shopChange('POST', `/coupons/kinds/${encodeURIComponent(k.id)}/stop`, body),
    });
  }

  function takeCoupon(c, { version }) {
    edit('收回优惠券', `<p>收回${esc(c.user)}的 ${yuan(c.amount).replace(/\.00$/, '')} 优惠券，之后不能再用。</p>`, {
      confirm: '收回', danger: true, message: '已收回', send: () => api.shopChange('POST', '/coupons/take', { id: c.id, version }),
    });
  }

  async function lookAtCoupons(k) {
    const line = (name, text) => `<div><dt>${name}</dt><dd class="num">${text}</dd></div>`;
    openModal(k.name, `<dl class="shop-sum">${line('优惠', esc(couponText(k)))}${line('怎么发', esc(wayText(k)))}${line('领到', `${k.issued} 张`)}${line('用掉', `${k.used} 张`)}${line('过期', `${k.expired} 张`)}${line('减了', yuan(k.off))}${line('用券订单实付', yuan(k.paid))}</dl>
      <div id="coupon-people" role="status"><span class="is-late">载入中…</span></div>`, '<button type="button" class="btn" data-modal-cancel>关闭</button>');
    const slot = d('#coupon-people');
    try {
      const { coupons } = await api.shopAdmin('/coupons/kinds/' + encodeURIComponent(k.id));
      if (slot?.isConnected) slot.innerHTML = coupons.length ? table(['用户', '领到', '状态'], coupons.map(c => `<tr><td class="cell-main">${esc(c.user)}</td><td class="num">${esc(fmtDateTime(c.createdAt))}</td><td>${couponState(c)}</td></tr>`)) + (coupons.length >= 200 ? '<p class="cell-sub">只列出最近 200 张</p>' : '') : '';
    } catch (err) { if (slot?.isConnected) slot.textContent = err.message; }
  }

  // --- Buying together ---

  function openTeams({ open: from, version }, open) {
    edit(open === 2 ? '开放给所有人' : open === 1 ? '只开放给内测用户' : '关闭拼团', open < from ? '<p>之后不能再开新团，进行中的团照常参加和成交。</p>' : '', {
      confirm: open > from ? '开放' : open ? '改为内测' : '关闭', message: '已保存', send: () => api.shopChange('PUT', '/teams/open', { open, version }),
    });
  }
  function editTeamOffer(o, { version }) {
    edit('拼团 · ' + o.name, `<label class="checkbox-row"><input type="checkbox" role="switch" id="t-on" ${o.active ? 'checked' : ''}><span>可以拼团</span></label>
      <dl class="shop-sum"><div><dt>普通价</dt><dd class="num">${yuan(o.list)}</dd></div>${o.floor ? `<div><dt>最低成交价</dt><dd class="num">${yuan(o.floor)}</dd></div>` : ''}</dl>
      <div class="form-grid">${field('t-price', '拼团价（元）', input('t-price', plain(o.price || discounted(o.list, 90, o.floor || 0)), 'inputmode="decimal"'))}${field('t-need', '几人成团', input('t-need', o.need || 3, 'type="number" min="2" max="10"'))}
      ${field('t-hours', '时限（小时）', input('t-hours', o.hours || 24, 'type="number" min="1" max="72"'))}${field('t-total', '最多卖几份', input('t-total', o.total || '', 'type="number" min="0" placeholder="留空不限"'))}</div>`, {
      message: '拼团已保存', send: body => api.shopChange('PUT', '/teams/offers/' + encodeURIComponent(o.productId), body),
      build(form) {
        const price = parseYuan(value(form, 't-price')), [need, hours, total] = ['t-need', 't-hours', 't-total'].map(id => Number(value(form, id) || 0));
        if (!(price >= 1)) throw new Error('请填写拼团价，最多两位小数');
        if (price >= o.list) throw new Error(`拼团价须低于普通价 ${yuan(o.list)}`);
        if (price < (o.floor || 0)) throw new Error(`拼团价低于最低成交价 ${yuan(o.floor)}`);
        if (!Number.isInteger(need) || need < 2 || need > 10) throw new Error('成团人数须为 2 至 10');
        if (!Number.isInteger(hours) || hours < 1 || hours > 72) throw new Error('时限须为 1 至 72 小时');
        if (!Number.isInteger(total) || total && total < need) throw new Error('最多卖几份不能少于一个团的人数');
        if (total && total < o.sold + o.held) throw new Error(`已卖和进行中的团一共占了 ${o.sold + o.held} 份，最多卖几份不能比这少`);
        return { active: checked(form, 't-on'), price, need, hours, total, version };
      },
    });
  }
  function endTeam(t) {
    edit('结束这个团', `<p>${t.people.length} 人已付的 ${yuan(t.paid)} 全额退回各自余额，这个团不能再参加。</p>`, {
      confirm: '结束并退款', danger: true, message: '已结束，款项已退回余额', send: () => api.shopChange('POST', `/teams/${encodeURIComponent(t.id)}/end`),
    });
  }

  // --- Gift codes ---

  function openGifts({ open: from, version }, open) {
    edit(open === 2 ? '开放给所有人' : open === 1 ? '只开放给内测用户' : '关闭礼品码', open < from ? '<p>之后不能再买和生成，已有的码照样能兑换和退回。</p>' : '', {
      confirm: open > from ? '开放' : open ? '改为内测' : '关闭', message: '已保存', send: () => api.shopChange('PUT', '/gifts/open', { open, version }),
    });
  }
  function makeGifts({ products, version }) {
    const idem = newIdem();
    edit('生成礼品码', `${field('g-product', '商品', `<select class="select" id="g-product">${products.map(p => `<option value="${esc(p.id)}">${esc(p.name)}，库存 ${p.stock}</option>`).join('')}</select>`)}
      ${field('g-count', '数量', input('g-count', 10, 'type="number" min="1" max="200"'))}${field('g-note', '备注', input('g-note', '', 'maxlength="100" placeholder="例如在哪里卖"'))}`, {
      confirm: '生成', message: '礼品码已生成', repeatable: true,
      build(form) {
        const count = Number(value(form, 'g-count')), productId = value(form, 'g-product');
        if (!productId) throw new Error('请先新建一件独享账号商品');
        if (!Number.isInteger(count) || count < 1 || count > 200) throw new Error('一次可生成 1 至 200 个');
        return { productId, count, note: value(form, 'g-note').trim(), idem, version };
      },
      send: body => api.shopChange('POST', '/gifts/batches', body),
    });
  }
  function exportGifts(b) {
    edit('导出礼品码', `<p>「${esc(b.note || b.name)}」共 ${b.readable} 个，只能导出一次，请保存好文件。</p>`, {
      confirm: '导出', repeatable: true, message: '文件已保存到下载目录',
      async send() {
        const { note, codes } = await api.shopChange('POST', `/gifts/batches/${encodeURIComponent(b.id)}/export`);
        const url = URL.createObjectURL(new Blob([giftFile(codes)], { type: 'text/csv' })), a = document.createElement('a');
        a.href = url;
        a.download = giftFileName(note, Date.now());
        a.click();
        setTimeout(() => URL.revokeObjectURL(url), 60000);
        return true;
      },
    });
  }
  function stopGifts(b, { version }) {
    const off = !b.disabled, set = () => api.shopChange('PUT', `/gifts/batches/${encodeURIComponent(b.id)}/disabled`, { disabled: off, version });
    edit(off ? '停用礼品码' : '启用礼品码', `<p>${off ? `停用「${esc(b.note || b.name)}」里还没兑换的 ${b.open} 个，已兑换的不受影响。` : `「${esc(b.note || b.name)}」里还没兑换的 ${b.open} 个可以再次兑换。`}</p>`, { confirm: off ? '停用' : '启用', danger: off, message: off ? '已停用' : '已启用', send: set });
  }
  async function lookAtGifts(b, { version }) {
    openModal(b.note || b.name, '<div id="gift-codes" role="status"><span class="is-late">载入中…</span></div>', '<button type="button" class="btn" data-modal-cancel>关闭</button>');
    const slot = d('#gift-codes');
    let gifts;
    try { ({ gifts } = await api.shopAdmin('/gifts/batches/' + encodeURIComponent(b.id))); } catch (err) { if (slot?.isConnected) slot.textContent = err.message; return; }
    if (!slot?.isConnected) return;
    slot.innerHTML = table(['尾号', '状态', ''], gifts.map(g => `<tr data-key="${esc(g.id)}"><td class="mono">${esc(g.tail)}</td><td>${esc(giftStates[g.status] || '待核对')}${g.user ? `<div class="cell-sub">${esc(g.user)}，${esc(fmtDateTime(g.closedAt))}</div>` : ''}</td>
      ${actions(!b.disabled && (g.status === 'open' || g.status === 'disabled') ? button(`data-gift-one="${esc(g.id)}"`, g.status === 'open' ? '停用' : '启用') : '')}</tr>`));
    for (const btn of slot.querySelectorAll('[data-gift-one]')) btn.onclick = () => {
      const g = gifts.find(g => g.id === btn.dataset.giftOne), off = g.status === 'open';
      edit(off ? '停用礼品码' : '启用礼品码', `<p>${off ? '停用' : '启用'}尾号 ${esc(g.tail)} 的礼品码。</p>`, { confirm: off ? '停用' : '启用', danger: off, message: off ? '已停用' : '已启用',
        send: () => api.shopChange('PUT', `/gifts/codes/${encodeURIComponent(g.id)}/disabled`, { disabled: off, version }) });
    };
  }
  async function reviewCard(g) {
    if (!g?.report) return;
    const send = action => api.shopChange('POST', `/gifts/sold/${encodeURIComponent(g.id)}/card`, { report: g.report, action });
    const title = '贺卡投诉 · 尾号 ' + g.tail;
    const task = openModal(title, '<p class="is-late" role="status">载入中…</p>');
    if (!task) return;
    let c;
    try { c = await send('view'); } catch (err) {
      if (dialogs.isCurrent(task)) openModal(title, `<p role="alert">${esc(err.message)}</p>`);
      return;
    }
    if (!dialogs.isCurrent(task)) return;
    const content = [['送给', c.to], ['祝福', c.text], ['落款', c.from]].filter(x => x[1])
      .map(([name, text]) => `<div><dt>${name}</dt><dd data-sensitive>${esc(text).replaceAll('\n', '<br>')}</dd></div>`).join('');
    openModal(title, `<dl class="shop-sum">${content}</dl>`, '<button type="button" class="btn" id="card-keep">保留</button><button type="button" class="btn btn--danger" id="card-hide">隐藏</button>');
    d('#card-hide').onclick = () => edit(title, '<p>清除贺卡文字并换回默认封面，礼品码仍能兑换。</p>', {
      confirm: '确认隐藏', danger: true, send: () => send('hide'), message: '已隐藏',
    });
    d('#card-keep').onclick = async () => {
      const result = await dialogs.runPending(() => send('keep'), { verify: async () => ({ adopted: await load(), committed: true }) });
      if (result?.ok) load();
    };
  }

  function returnGift(g) {
    edit('退回余额 · ' + g.buyer, `<p>退回后尾号 ${esc(g.tail)} 的码不能再兑换，${yuan(g.price)} 退回${esc(g.buyer)}的余额。</p>`, {
      confirm: '退回', danger: true, message: '金额已退回余额', send: () => api.shopChange('POST', `/gifts/sold/${encodeURIComponent(g.id)}/return`),
    });
  }

  function editUserLevel(u, { levels, users, version }) {
    const m = users.find(x => x.id === u.id), now = levels.find(l => l.rank === m.rank);
    edit('会员等级 · ' + u.name, `<dl class="shop-sum"><div><dt>累计消费</dt><dd class="num">${yuan(m.spent)}</dd></div><div><dt>现在</dt><dd>${now ? `<span class="level-name">${moon(now.rank)}${esc(now.name)}</span>` : '没有等级'}</dd></div></dl>
      ${field('u-level', '定级', `<select class="select" id="u-level"><option value="0">按累计消费</option>${levels.map(l => `<option value="${l.rank}" ${m.atLeast === l.rank ? 'selected' : ''}>至少${esc(l.name)}</option>`).join('')}</select>`)}`, {
      message: '等级已保存', build: form => ({ atLeast: Number(value(form, 'u-level')), version }), send: body => api.shopChange('PUT', '/levels/users/' + encodeURIComponent(u.id), body),
    });
  }

  function deleteProduct(p) {
    edit('删除商品', `<p>删除「${esc(p.name)}」后不能恢复，已有订单不变。</p>`, {
      confirm: '删除', danger: true, message: '商品已删除',
      async send() {
        try { await api.shopChange('DELETE', '/products/' + encodeURIComponent(p.id), { version: p.version }); } catch (err) {
          if (err.code !== 'product_deleted') throw err; // somebody was quicker
        }
        return true;
      },
    });
  }

  /** What becomes of the money of an order that somebody else has paid for. */
  function giftText(act, { gift, refund }, renewal) {
    const to = gift.buyer && `退回${gift.buyer}的余额`;
    if (act === 'cancel') return gift.buyer ? `${yuan(gift.cash + gift.bonus)} 全额${to}。` : '这个码是后台生成的，没有可退的钱。';
    if (act === 'refund') return `收回当前的卡。${gift.buyer ? `按剩余时间，${yuan(refund.gift.cash + refund.gift.bonus)} ${to}。` : '这个码是后台生成的，没有可退的钱。'}${renewal ? `取消续费，${yuan(renewal.cash + renewal.bonus)} 退回用户。` : ''}`;
    return '';
  }

  async function openOrder(o) {
    openModal('订单 · ' + o.name, '<p role="status" id="order-loading" class="is-late">正在读取订单…</p>');
    const loading = d('#order-loading');
    let detail;
    try { detail = await api.shopAdmin('/orders/' + encodeURIComponent(o.id)); } catch (err) {
      if (loading?.isConnected) loading.textContent = err.message;
      return;
    }
    if (!loading?.isConnected) return;
    const actions = orderActions(o), renewal = detail.refund?.parts.find(x => x.cancelled);
    openModal('订单 · ' + o.name, `${exclusionHTML(detail.exclusion)}<dl class="shop-sum"><div><dt>订单号</dt><dd class="mono">${esc(o.id)}</dd></div><div><dt>用户</dt><dd>${esc(o.tenantName)}</dd></div><div><dt>状态</dt><dd>${badge(orderStatus(o))}</dd></div>
        <div><dt>实付</dt><dd>${yuan(o.cash)} 充值余额 + ${yuan(o.bonus)} 返利余额</dd></div>${detail.refund ? `<div><dt>现在退款，退回余额</dt><dd>${yuan(detail.refund.cash)} + ${yuan(detail.refund.bonus)}</dd></div>` : ''}
        ${detail.gift ? `<div><dt>礼品码</dt><dd>${detail.gift.buyer ? `${esc(detail.gift.buyer)}送的，实付 ${yuan(detail.gift.cash + detail.gift.bonus)}` : `后台生成${detail.gift.note ? `，${esc(detail.gift.note)}` : ''}`}，尾号 <span class="mono">${esc(detail.gift.tail)}</span></dd></div>` : ''}${detail.refund?.gift?.buyer ? `<div><dt>退给${esc(detail.refund.gift.buyer)}</dt><dd>${yuan(detail.refund.gift.cash)} + ${yuan(detail.refund.gift.bonus)}</dd></div>` : ''}
        ${detail.price?.kind === 'level' ? priceParts({ listPrice: detail.price.base, listName: detail.price.base < detail.price.list ? '原价' : '普通价', price: detail.price.own, priceName: detail.price.kindName }).map(([name, n]) => `<div><dt>${esc(name)}</dt><dd class="num">${yuan(n)}</dd></div>`).join('') : ''}
        ${detail.price?.kind === 'team' ? teamParts({ price: detail.price.pay, base: detail.price.base, baseName: detail.price.base === detail.price.list ? '普通价' : '原价' }).map(([name, n]) => `<div><dt>${esc(name)}</dt><dd class="num">${yuan(n)}</dd></div>`).join('') : ''}
        ${detail.price?.couponOff ? `<div><dt>优惠券</dt><dd class="num">${esc(detail.price.couponName)} ${yuan(-detail.price.couponOff)}</dd></div>` : ''}
        ${o.cardEmail ? `<div><dt>账号</dt><dd>${esc(o.cardEmail)}</dd></div>` : ''}${o.endsAt ? `<div><dt>到期</dt><dd>${esc(fmtDateTime(o.endsAt))}</dd></div>` : ''}
        ${o.parentId ? `<div><dt>续费自</dt><dd class="mono">${esc(o.parentId)}</dd></div>` : ''}${o.renewalId ? `<div><dt>续费单</dt><dd class="mono">${esc(o.renewalId)}</dd></div>` : ''}</dl>
      <h3 class="field__label">处理记录</h3><ul class="shop-events">${detail.events.map(e => `<li><span class="num muted">${esc(fmtDateTime(e.at))}</span> ${esc(e.status === 'queued' ? '等待交付' : orderStatus({ ...o, status: e.status, reissue: false })[0])}
        ${e.note ? ` · ${esc(e.note)}` : ''}</li>`).join('')}</ul>`,
    '<button type="button" class="btn" data-modal-cancel>关闭</button>' + actions.map(a => `<button type="button" class="btn ${a === 'cover' || a === 'reissue' && o.excluded ? '' : a === 'complete' || a === 'reissue' || a === 'answer' ? 'btn--primary' : 'btn--ghost-danger'}" data-order-action="${a}">${actionText[a][0]}</button>`).join(''));
    for (const btn of document.querySelectorAll('[data-order-action]')) btn.onclick = () => {
      const act = btn.dataset.orderAction, [name, done, text] = actionText[act];
      edit(name + ' · ' + o.tenantName, `<p>${esc(detail.gift && giftText(act, detail, renewal) || text)}${act === 'refund' && detail.refund && !detail.gift ? ` 预计退回 ${yuan(detail.refund.cash + detail.refund.bonus)}${renewal ? `，其中取消续费退回 ${yuan(renewal.cash + renewal.bonus)}` : ''}。` : ''}</p>${act === 'cover' ? '' : field('o-note', act === 'answer' ? '回复内容' : '处理说明', input('o-note', '', 'maxlength="200"'), act === 'answer' ? '用户会看到' : '记录在订单里')}`, {
        confirm: name, danger: act === 'refund' || act === 'cancel', message: done, build: form => act === 'cover' ? {} : ({ note: value(form, 'o-note').trim(), ...(act === 'answer' && { helpNo: o.helpNo }), ...(act === 'reissue' && { cardId: o.cardId }) }),
        send: body => api.shopChange('POST', `/orders/${encodeURIComponent(o.id)}/${act}`, body),
      });
    };
  }

  function adjust(u) {
    const idem = newIdem();
    edit('调整余额 · ' + u.name, `<p class="cell-sub">当前充值余额 ${yuan(u.cash)}，返利余额 ${yuan(u.bonus)}。扣款请填负数。</p>
      <div class="form-grid">${field('a-cash', '充值余额（元）', input('a-cash', '', 'inputmode="decimal" placeholder="例如 100 或 -20"'))}${field('a-bonus', '返利余额（元）', input('a-bonus', '', 'inputmode="decimal"'))}</div>
      ${field('a-reason', '原因（必填）', input('a-reason', '', 'maxlength="200"'), '会显示在用户的流水里')}`, {
      confirm: '确认调整', repeatable: true, message: w => `调整完成，余额 ${yuan(w.cash + w.bonus)}`,
      build(form) {
        const cash = parseSigned(value(form, 'a-cash')), bonus = parseSigned(value(form, 'a-bonus')), reason = value(form, 'a-reason').trim();
        if (Number.isNaN(cash) || Number.isNaN(bonus)) throw new Error('金额最多两位小数');
        if (!cash && !bonus) throw new Error('请填写要调整的金额');
        if (!reason) throw new Error('请填写原因');
        return { cash, bonus, reason, idem };
      },
      send: body => api.shopChange('POST', `/wallets/${encodeURIComponent(u.id)}/adjust`, body),
    });
  }

  async function ledger(u) {
    openModal('余额流水 · ' + u.name, '<div id="ledger" role="status"><span class="is-late">载入中…</span></div>', '<button type="button" class="btn" data-modal-cancel>关闭</button>');
    const slot = d('#ledger');
    try {
      const { entries } = await api.shopAdmin(`/wallets/${encodeURIComponent(u.id)}?limit=100`);
      if (slot?.isConnected) slot.innerHTML = entriesTable(entries);
    } catch (err) { if (slot?.isConnected) slot.textContent = err.message; }
  }

  function editGoal({ open, steps, min, version }) {
    const none = { people: 0, amount: 0 };
    let due = none, look = () => {}, other = false; // other: something else is due by now
    const read = form => {
      const least = parseYuan(value(form, 'goal-min'));
      const list = readSteps(steps.map((_, i) => [value(form, 'goal-need-' + i), value(form, 'goal-amount-' + i)]), parseYuan);
      if (!value(form, 'goal-min').trim() || !(least >= 0)) throw new Error('请填写好友单笔最低实付，最多两位小数');
      const to = Number(value(form, 'goal-open'));
      if (to && !list.some(s => s.need)) throw new Error('请至少填写一档');
      return { open: to, min: least, steps: list, version };
    };
    edit('奖励设置', `${field('goal-open', '开放给', `<select class="select" id="goal-open">${scopes.map((name, i) => `<option value="${i}" ${i === open ? 'selected' : ''}>${name}</option>`).join('')}</select>`)}
      <div class="goal-rows"><span class="field__label">邀请满（位）</span><span class="field__label">一次性奖励（元）</span>${steps.map((s, i) =>
        input('goal-need-' + i, s.need || '', `inputmode="numeric" aria-label="第 ${i + 1} 档，邀请满几位"`) + input('goal-amount-' + i, s.amount ? plain(s.amount) : '', `inputmode="decimal" aria-label="第 ${i + 1} 档，奖励多少元"`)).join('')}</div>
      ${field('goal-min', '好友单笔最低实付（元）', input('goal-min', plain(min), 'inputmode="decimal"'))}
      <div class="banner banner--warn" id="goal-due" role="status" hidden><div class="banner__body"></div></div>
      <div class="form-error goal-unknown" id="goal-unknown" role="alert" hidden><span></span> <button type="button" class="btn btn--sm">重试</button></div>`, {
      message: '已保存', build: form => ({ ...read(form), due }),
      send: body => api.shopChange('PUT', '/goal', body).catch((err) => { other = err.code === 'goal_due'; throw err; }),
      refused() { if (other) look(); other = false; },
      // What this pays at once is worked out by the server. Until it has said so for
      // what is in the form now, nothing can be saved.
      ready(form) {
        const reads = createLatestRequest(), act = d('[form="shop-edit"][type="submit"]'), line = form.querySelector('#goal-due'), unknown = form.querySelector('#goal-unknown');
        let timer;
        const show = (v) => {
          due = v;
          line.hidden = !v.people;
          line.firstElementChild.textContent = dueText(v);
          act.textContent = dueButton(v);
          act.disabled = false;
        };
        look = () => {
          clearTimeout(timer);
          reads.abort();
          form.querySelector('[data-error]').hidden = true; // it was about what is gone now
          unknown.hidden = true;
          let body;
          try { body = read(form); } catch { show(none); return; } // saving says what is wrong
          show(none);
          act.disabled = true;
          timer = setTimeout(async () => {
            const task = reads.next('due');
            const current = () => reads.isCurrent(task) && form.isConnected;
            try {
              const v = await api.shopChange('POST', '/goal/try', body);
              if (current()) show(v);
            } catch (err) {
              if (!current() || err.status === 401) return;
              unknown.firstElementChild.textContent = err.message;
              unknown.hidden = false;
            }
          }, 250);
        };
        form.addEventListener('input', look);
        unknown.lastElementChild.onclick = look;
        look();
      },
    });
  }

  function editInvite(v) {
    const mine = v?.tenantId;
    edit(v ? '编辑邀请码 ' + v.code : '新建邀请码', `${v ? '' : field('i-owner', '归属', `<select class="select" id="i-owner"><option value="">官方邀请码（不产生返利）</option>${(snapshot()?.tenants || []).filter(t => !t.isAdmin && !t.staff).map(t =>
        `<option value="${esc(t.id)}">${esc(t.name)}</option>`).join('')}</select>`, '为用户新建会替换其原邀请码，已有邀请关系不变')}
      ${field('i-note', '备注', input('i-note', v?.note, 'maxlength="100"'))}
      <div class="form-grid">${field('i-max', '人数上限', input('i-max', v?.maxUses || 0, 'type="number" min="0"'), '0 为不限')}${field('i-end', '有效期至', input('i-end', v?.expiresAt ? localDay(v.expiresAt) : '', 'type="date"'), '留空为长期')}</div>
      ${mine ? '' : field('i-group', '注册后加入价格组', `<select class="select" id="i-group"><option value="">不加入</option>${data.groups.map(g => `<option value="${esc(g.id)}" ${g.id === v?.priceGroup ? 'selected' : ''}>${esc(g.name)}</option>`).join('')}</select>`, '绑定价格组时，必须设置人数上限和有效期')}
      ${v ? `<label class="checkbox-row"><input type="checkbox" role="switch" id="i-on" ${v.status === 'active' ? 'checked' : ''}><span>启用</span></label>` : ''}`, {
      message: v ? '邀请码已更新' : r => `已生成邀请码 ${r.code}`,
      build(form) {
        const maxUses = Number(value(form, 'i-max') || 0), day = value(form, 'i-end'), tenantId = v ? '' : value(form, 'i-owner');
        const priceGroup = mine ? '' : value(form, 'i-group');
        if (!Number.isInteger(maxUses) || maxUses < 0) throw new Error('人数上限须为整数');
        if (tenantId && priceGroup) throw new Error('用户的邀请码不能绑定价格组');
        if (priceGroup && (!maxUses || !day)) throw new Error('绑定价格组时，请设置人数上限和有效期');
        return { tenantId, note: value(form, 'i-note').trim(), maxUses, expiresAt: day ? Date.parse(endOfLocalDayISO(day)) / 1000 : 0, priceGroup, ...(v && { enabled: checked(form, 'i-on') }) };
      },
      send: body => v ? api.shopChange('PUT', '/invites/' + encodeURIComponent(v.code), body) : api.shopChange('POST', '/invites', body),
    });
  }

  function editGroup(g) {
    edit(g ? '编辑价格组' : '新建价格组', `${field('g-name', '名称', input('g-name', g?.name, 'maxlength="60"'), '只有管理员能看到')}
      <div class="field"><span class="field__label">固定价格（元）</span><span class="field__hint">留空的商品没有组价</span></div>
      ${data.products.map(p => `<div class="shop-price-row"><label for="gp-${esc(p.id)}">${esc(p.name)}<span class="cell-sub">普通价 ${yuan(p.price)}</span></label>${input('gp-' + p.id, g && p.id in g.prices ? plain(g.prices[p.id]) : '', `inputmode="decimal" data-price="${esc(p.id)}"`)}</div>`).join('')}`, {
      message: '价格组已保存',
      build(form) {
        const name = value(form, 'g-name').trim(), prices = {};
        if (!name) throw new Error('请填写名称');
        for (const el of form.querySelectorAll('[data-price]')) {
          if (!el.value.trim()) continue;
          prices[el.dataset.price] = parseYuan(el.value);
          if (!(prices[el.dataset.price] >= 1)) throw new Error('价格最多两位小数，且须大于 0');
        }
        return { id: g?.id || '', name, version: g?.version || 0, prices };
      },
      send: body => api.shopChange('POST', '/groups', body),
    });
  }

  function editMembers(g) {
    const users = data.users.slice().sort((a, b) => (b.group === g.id) - (a.group === g.id) || a.name.localeCompare(b.name, 'zh-CN'));
    edit('成员 · ' + g.name, `<div class="shop-members">${users.map(u => `<label class="checkbox-row"><input type="checkbox" value="${esc(u.id)}" ${u.group === g.id ? 'checked' : ''}>
        <span>${esc(u.name)} <span class="cell-sub">${esc(fmtDate(u.createdAt))}${u.group && u.group !== g.id ? ` · 现在属于 ${esc(data.groups.find(x => x.id === u.group)?.name || '其他组')}` : ''}</span></span></label>`).join('') || '<p>暂无用户</p>'}</div>
      ${field('m-before', '或加入此日期及之前注册的全部用户', input('m-before', '', 'type="date"'), '已经在其他价格组的用户不受影响')}<p class="field__hint">移出后不再有组价，已有订单不变。</p>`, {
      confirm: '保存成员', message: '成员已更新',
      build(form) {
        const before = value(form, 'm-before'), on = new Set([...form.querySelectorAll('.shop-members input:checked')].map(el => el.value));
        const add = users.filter(u => on.has(u.id) && u.group !== g.id).map(u => u.id), remove = users.filter(u => !on.has(u.id) && u.group === g.id).map(u => u.id);
        if (!before && !add.length && !remove.length) throw new Error('没有要更改的成员');
        return { add, remove, before };
      },
      async send({ add, remove, before }) {
        const path = `/groups/${encodeURIComponent(g.id)}/members`;
        if (remove.length) await api.shopChange('POST', path + '/remove', { ids: remove });
        if (add.length) await api.shopChange('POST', path, { ids: add });
        if (before) await api.shopChange('POST', path, { registeredFrom: 0, registeredTo: Math.floor(Date.parse(endOfLocalDayISO(before)) / 1000) + 1 });
        return true;
      },
    });
  }

  async function onClick(event) {
    const btn = event.target.closest('button');
    if (!btn || btn.disabled) return;
    const set = btn.dataset, find = (list, key, id) => data?.[list]?.find(x => x[key] === id);
    if (set.shopView) { view = set.shopView; load(); }
    else if ('shopReload' in set) load();
    else if ('product' in set) editProduct(find('products', 'id', set.product));
    else if (set.deleteProduct) deleteProduct(find('products', 'id', set.deleteProduct));
    else if (set.order) openOrder(find('orders', 'id', set.order));
    else if (set.adjust) adjust(find('users', 'id', set.adjust));
    else if (set.ledger) ledger(find('users', 'id', set.ledger));
    else if (set.inviteList) { inviteList = set.inviteList; morph($('#shop-body'), drawers.invites(data)); }
    else if ('goalEdit' in set) editGoal(data.goal);
    else if ('invite' in set) editInvite(find('invites', 'code', set.invite));
    else if ('group' in set) editGroup(find('groups', 'id', set.group));
    else if (set.couponList) { couponList = set.couponList; morph($('#shop-body'), drawers.coupons(data)); }
    else if ('couponKind' in set) editCoupons(find('kinds', 'id', set.couponKind), data);
    else if ('couponGive' in set) giveCoupons(set.couponGive);
    else if (set.couponLook) lookAtCoupons(find('kinds', 'id', set.couponLook));
    else if (set.couponStop) stopCoupons(find('kinds', 'id', set.couponStop), data);
    else if (set.couponTake) takeCoupon(find('given', 'id', set.couponTake), data);
    else if (set.teamList) { teamList = set.teamList; load(); }
    else if (set.teamOffer) editTeamOffer(find('offers', 'productId', set.teamOffer), data);
    else if (set.teamEnd) endTeam(find('teams', 'id', set.teamEnd));
    else if (set.giftList) { giftList = set.giftList; morph($('#shop-body'), drawers.gifts(data)); }
    else if ('giftNew' in set) makeGifts(data);
    else if (set.giftExport) exportGifts(find('batches', 'id', set.giftExport));
    else if (set.giftBatch) lookAtGifts(find('batches', 'id', set.giftBatch), data);
    else if (set.giftOff) stopGifts(find('batches', 'id', set.giftOff), data);
    else if (set.cardReview) reviewCard(find('reports', 'id', set.cardReview));
    else if (set.giftReturn) returnGift(find('sold', 'id', set.giftReturn));
    else if ('levelsEdit' in set) editLevels(data);
    else if (set.levelPrices) editLevelPrices(find('products', 'id', set.levelPrices), data);
    else if (set.userLevel) editUserLevel(find('users', 'id', set.userLevel), data.levels);
    else if (set.members) editMembers(find('groups', 'id', set.members));
    else if (set.copy) copyFrom(btn, set.copy);
    else if (set.deleteGroup) {
      const g = find('groups', 'id', set.deleteGroup);
      edit('删除价格组', `<p>删除「${esc(g.name)}」。${g.members} 名成员不再有组价，已有订单不变。</p>`, { confirm: '删除', danger: true, message: '价格组已删除', send: () => api.shopChange('DELETE', '/groups/' + encodeURIComponent(g.id)) });
    // Money goes back to the balance only. This settles what older versions began.
    } else if (set.refundResult) {
      const t = find('topups', 'no', set.refundResult);
      edit('确认退款结果', `<p>请先在支付后台核对充值单 <span class="mono">${esc(t.no)}</span>（${esc(t.tenantName)}，${yuan(t.amount)}）。</p>
        <label class="checkbox-row"><input type="radio" name="r-done" value="1"><span>已退款，不再退回余额</span></label><label class="checkbox-row"><input type="radio" name="r-done" value="0"><span>没有退款，把金额退回用户余额</span></label>`, {
        message: '退款结果已记录',
        build(form) { const on = form.querySelector('[name="r-done"]:checked'); if (!on) throw new Error('请选择核对结果'); return { refunded: on.value === '1' }; },
        send: body => api.shopChange('POST', `/topups/${encodeURIComponent(t.no)}/refund-result`, body),
      });
    } else if ('alertsSeen' in set || set.more) {
      const at = view;
      setBusy(btn, true, '处理中…');
      try {
        if (set.more) await loadMore(btn, set.more);
        else { await api.alertsSeen(Math.max(...data.alerts.map(a => a.id))); if (view === at) load(); }
      } catch (err) { if (err.status !== 401) toast(err.message, 'error'); } finally { if (btn.isConnected) setBusy(btn, false); }
    }
  }

  async function loadMore(btn, from) {
    const at = view, body = $('#shop-body');
    const path = { orders: `/orders?limit=50&status=${orderFilter}&before=${from}`, topups: `/topups?limit=50&offset=${from}${attention ? '&attention=1' : ''}`, entries: `/entries?limit=50&before=${from}`, gifts: `/gifts/sold?limit=50&before=${from}`, teams: `/teams/list?limit=50&status=${teamList}&before=${from}` }[at];
    const before = data, page = await api.shopAdmin(path);
    if (view !== at || !btn.isConnected) return;
    if (data !== before) { load(); return; } // the list was read again meanwhile
    if (at === 'teams') {
      data.teams = data.teams.concat(page.teams);
      morph(body, drawers.teams(data));
      return;
    }
    if (at === 'gifts') {
      data.sold = data.sold.concat(page.gifts);
      morph(body, drawers.gifts(data));
      return;
    }
    data[at] = data[at].concat(page[at]);
    const next = at === 'orders' ? page.next : page[at].length < 50 ? 0 : at === 'topups' ? Number(from) + 50 : page[at].at(-1).id;
    if (at === 'entries') {
      const older = document.createElement('div');
      older.innerHTML = entriesTable(page.entries, nameOf);
      body.querySelector('#entry-list tbody')?.append(...older.querySelectorAll('tbody tr'));
    }
    else body.querySelector('tbody').insertAdjacentHTML('beforeend', page[at].map(at === 'orders' ? orderRow : topupRow).join(''));
    if (next) btn.dataset.more = next; else btn.remove();
  }

  let onUnseen = () => {};
  const publish = () => onUnseen(unseen);
  return {
    show,
    close() { requests.abort(); },
    reload() { if ($('#shop-admin')) load(); },
    reset() { requests.abort(); view = 'overview'; couponList = 'kinds'; giftList = 'batches'; teamList = 'waiting'; inviteList = 'people'; data = undefined; unread = false; orderFilter = userSearch = ''; attention = false; unseen = 0; publish(); },
    /** Another page sends somebody here, for one kind of work. */
    open(name) {
      orderFilter = name === 'queued' ? 'queued' : '';
      attention = name === 'issues';
      view = { queued: 'orders', issues: 'topups' }[name] || name;
      if ($('#shop-admin')) load();
    },
    /** The dialog of one order, from any page. */
    order(o) { openOrder(o); },
    /** Counts unread alerts for the navigation. */
    async watch(fn) {
      onUnseen = fn;
      const current = snapshot();
      try {
        const { alerts } = await api.alerts();
        if (current && snapshot()?.role === 'platform') { unseen = alerts.filter(a => !a.seen).length; publish(); }
      } catch { /* the page itself reports errors */ }
    },
  };
}

function localDay(iso) {
  const t = new Date(iso);
  return `${t.getFullYear()}-${String(t.getMonth() + 1).padStart(2, '0')}-${String(t.getDate()).padStart(2, '0')}`;
}
