// Shop administration: products, orders, money, invitations and price groups.
// Nothing here is part of /api/state. Every view loads when it is opened.
import { api, createLatestRequest } from '../api.js';
import { enter, morph } from '../motion.js';
import { copyFrom, endOfLocalDayISO, esc, fmtDate, fmtDateTime, setBusy } from '../format.js';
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

/** What an administrator can do with an order now. */
export function orderActions(o) {
  // A request stays open when the order ends, somebody still waits for it.
  const answer = o.help ? ['answer'] : [];
  if (o.status === 'queued') return o.effect === 'manual' ? ['complete', 'cancel'] : ['cancel'];
  if (forCard(o) && (o.status === 'active' || o.status === 'aftersale')) return [...answer, ...(o.reissue ? [] : ['reissue']), 'refund'];
  return answer;
}

const actionText = {
  answer: ['回复申请', '已回复', '只回复用户并结束这次售后申请，不更换账号，也不退款。补发或退款会自动结束申请。'],
  complete: ['标记完成', '已完成', '确认人工服务已经处理完毕。'],
  cancel: ['取消并退款', '订单已取消，金额已退回', '付款金额按原来的余额类型全额退回。'],
  reissue: ['补发新卡', '已转入补发', '收回当前的卡，按剩余时间补发一张新卡。没有库存时排在队首。'],
  refund: ['退款', '已退款', '按剩余时间比例退回余额，并收回当前的卡。'],
};
const alertNames = {
  order_help: '用户申请售后', auto_reissue_limit: '自动补发已达上限', product_unlisted: '商品已下架',
  account_guessing: '账号被反复尝试登录', admin_key_used: '使用了管理密钥', admin_key_failed: '管理密钥登录失败', signup_burst: '邀请码短时间大量注册', large_adjust: '大额手动加款',
  payment_foreign: '收到其他站点的支付通知', payment_mismatch: '付款与充值单不一致', payment_unknown: '付款找不到充值单', refund_unclear: '退款结果不明确', wallet_mismatch: '钱包与流水不一致',
};
const views = [['overview', '概览'], ['products', '商品'], ['orders', '订单'], ['users', '用户余额'], ['topups', '充值'], ['entries', '流水'], ['invites', '邀请码'], ['groups', '价格组'], ['alerts', '告警']];
const orderFilters = [['', '全部'], ['queued', '排队中'], ['active', '使用中'], ['aftersale', '售后中'], ['ended', '已结束'], ['cancelled', '已取消'], ['refunded', '已退款']];

const badge = ([label, tone]) => `<span class="badge badge--${tone}">${esc(label)}</span>`;
const table = (heads, rows, empty = '暂无记录') => rows.length
  ? `<div class="table-wrap"><table><thead><tr>${heads.map(h => `<th>${h}</th>`).join('')}</tr></thead><tbody>${rows.join('')}</tbody></table></div>`
  : `<div class="empty"><div class="empty__title">${empty}</div></div>`;
const field = (id, label, input, hint = '') => `<div class="field"><label class="field__label" for="${id}">${label}</label>${input}${hint ? `<span class="field__hint">${hint}</span>` : ''}</div>`;
const input = (id, value = '', attrs = '') => `<input class="input" id="${id}" value="${esc(value)}" autocomplete="off" ${attrs}>`;
const button = (attrs, text, cls = '') => `<button type="button" class="btn btn--sm ${cls}" ${attrs}>${text}</button>`;

export function createShopAdmin({ workspace, snapshot, openModal, closeModal, dialogs, toast }) {
  const requests = createLatestRequest();
  let view = 'overview', data, orderFilter = '', userSearch = '', attention = false, unseen = 0;
  const $ = (sel, root = workspace()) => root?.querySelector(sel);
  const d = sel => document.querySelector(sel);
  const nameOf = id => snapshot()?.tenants?.find(t => t.id === id)?.name || id || '—';

  function show() {
    if (!$('#shop-admin')) {
      workspace().innerHTML = `<div id="shop-admin" class="shop-admin"><div class="segmented" id="shop-tabs" role="group" aria-label="商店分类">
        ${views.map(([id, name]) => `<button type="button" class="segmented__item" data-shop-view="${id}">${name}</button>`).join('')}</div><div id="shop-body"></div></div>`;
      $('#shop-admin').onclick = onClick;
      load();
    }
  }

  async function load() {
    const task = requests.next(view), body = $('#shop-body');
    if (!body) return;
    for (const btn of $('#shop-tabs').children) {
      btn.classList.toggle('is-active', btn.dataset.shopView === view);
      btn.setAttribute('aria-pressed', String(btn.dataset.shopView === view));
      if (btn.dataset.shopView === 'alerts') btn.textContent = '告警' + (unseen ? ` (${unseen})` : '');
    }
    // The old view stays, dimmed and out of reach, until the next one is here.
    if (!body.dataset.view) body.innerHTML = '<div class="panel empty is-late" role="status">载入中…</div>';
    const from = views.findIndex(([id]) => id === body.dataset.view), to = views.findIndex(([id]) => id === view);
    const other = from !== to;
    body.inert = other && from >= 0;
    body.classList.toggle('is-stale', body.inert);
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
    } catch (err) {
      if (!requests.isCurrent(task) || !body.isConnected || err.status === 401) return;
      if (!other) {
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
    orders: task => api.shopAdmin(`/orders?limit=50&status=${orderFilter}`, task),
    topups: task => api.shopAdmin(`/topups?limit=50${attention ? '&attention=1' : ''}`, task),
    entries: task => api.shopAdmin('/entries?limit=50', task),
    invites: async task => { const [list, groups] = await Promise.all([api.shopAdmin('/invites', task), api.shopAdmin('/groups', task)]); return { ...list, groups: groups.groups }; },
    groups: async task => { const [groups, shop] = await Promise.all([api.shopAdmin('/groups', task), api.shopAdmin('', task)]); return { ...groups, products: shop.products }; },
    users: task => api.shopAdmin('/groups', task),
    alerts: task => api.alerts(task),
  };

  const panel = (title, body, extra = '') => `<section class="panel"><div class="panel__head"><h2 class="panel__title">${title}</h2><div class="toolbar">${extra}</div></div>${body}</section>`;
  const orderRow = o => `<tr data-key="${esc(o.id)}"><td class="mono shop-fixed" title="${esc(o.id)}">…${esc(o.id.slice(-8))}<div class="cell-sub">${esc(fmtDateTime(o.paidAt))}</div></td><td class="shop-fixed shop-user" title="${esc(o.tenantName)}">${esc(o.tenantName)}${o.groupName ? `<div class="cell-sub">${esc(o.groupName)}</div>` : ''}</td>
    <td class="shop-product">${esc(o.name)}<div class="cell-sub">${esc(productTerms(o))}</div></td><td class="num">${yuan(o.cash + o.bonus)}${o.refundedCash + o.refundedBonus ? `<div class="cell-sub">已退 ${yuan(o.refundedCash + o.refundedBonus)}</div>` : ''}</td>
    <td>${badge(orderStatus(o))}<div class="cell-sub">${o.endsAt ? esc(fmtDateTime(o.endsAt)) + ' 到期' : o.renewsAt ? esc(fmtDateTime(o.renewsAt)) + ' 换新账号' : ''}</div>${o.autoReissues ? `<div class="cell-sub">自动补发 ${o.autoReissues} 次</div>` : ''}${o.help ? `<div class="cell-error">申请售后：${esc(o.help)}</div>` : ''}</td><td>${esc(o.cardEmail || '—')}</td>
    <td><div class="row-actions">${button(`data-order="${esc(o.id)}"`, '处理')}</div></td></tr>`;
  const topupRow = t => `<tr data-key="${esc(t.no)}"><td class="mono">${esc(t.no)}<div class="cell-sub">${esc(fmtDateTime(t.createdAt))}</div></td><td>${esc(t.tenantName)}</td><td class="num">${yuan(t.amount)}</td>
    <td>${badge(topupNames[t.status] || ['待核对', 'neutral'])}${t.purchase ? `<div class="cell-sub">${esc(purchaseNote(t))}</div>` : ''}${t.problem ? `<div class="cell-error">${esc(t.problem)}</div>` : ''}</td><td class="mono">${esc(t.providerNo || '—')}</td>
    <td><div class="row-actions">${t.status === 'paid' ? button(`data-refund-topup="${esc(t.no)}"`, '原路退款') : ''}${t.status === 'refunding' ? button(`data-refund-result="${esc(t.no)}"`, '确认退款结果', 'btn--primary') : ''}</div></td></tr>`;

  const drawers = {
    overview({ overview: o, settings: s, canTopup }) {
      const kpi = (label, value, sub = '') => `<div class="kpi-card"><div class="kpi-card__label">${label}</div><div class="kpi-card__value">${value}</div><div class="kpi-card__sub">${sub}</div></div>`;
      const plan = map => ['plus', 'pro'].map(p => `${p === 'plus' ? 'Plus' : 'Pro'} ${map?.[p] || 0}`).join(' · ');
      return (o.mismatches?.length ? `<div class="banner banner--danger" role="alert"><div class="banner__body">${o.mismatches.length} 个用户的余额与流水不一致，请先暂停商店再核对：${esc(o.mismatches.map(nameOf).join('、'))}</div></div>` : '') +
        `<div class="kpi-grid">${kpi('今日充值', yuan(o.todayTopups), '北京时间')}${kpi('今日订单', yuan(o.todayOrders), `退款 ${yuan(o.todayRefunds)}`)}
          ${kpi('可售库存', plan(o.stock), `3 天内换新 ${plan(o.renewals)}`)}${kpi('排队待交付', plan(o.waiting), `人工服务 ${o.manual}`)}
          ${kpi('售后中', o.aftersale, `用户申请 ${o.help} · 7 天内到期 ${o.endingSoon}${o.autoReissued ? ` · 24 小时内自动补发 ${o.autoReissued}` : ''}`)}${kpi('用户余额合计', yuan(o.balances), `待核对充值 ${o.topupIssues}`)}</div>` +
        panel('商店设置', `<form id="shop-settings" class="form-stack shop-form" novalidate>
          <label class="checkbox-row"><input type="checkbox" id="set-paused" ${s.paused ? 'checked' : ''}><span>暂停商店。停止下单和充值，已有服务不受影响</span></label>
          <label class="checkbox-row"><input type="checkbox" id="set-reissue" ${s.autoReissue ? 'checked' : ''}><span>账号被封或掉订阅时自动补发</span></label>
          <div class="form-grid" data-reissue><div class="field"><label class="field__label" for="set-reissue-daily">24 小时最多自动补发</label>${input('set-reissue-daily', s.autoReissueDaily, 'type="number" min="1" max="1000"')}</div></div>
          <div class="form-grid">${field('set-rebate', '返利比例（%）', input('set-rebate', plain(s.rebateBp), 'inputmode="decimal"'))}${field('set-days', '返利到账天数', input('set-days', s.rebateDays, 'type="number" min="0" max="90"'))}
          ${field('set-min', '单笔充值下限（元）', input('set-min', plain(s.topupMin), 'inputmode="decimal"'))}${field('set-max', '单笔充值上限（元）', input('set-max', plain(s.topupMax), 'inputmode="decimal"'))}</div>
          ${canTopup ? '' : '<p class="field__hint">支付通道未配置，用户不能自助充值。可在「用户余额」中手动加款。</p>'}
          <div class="form-error" role="alert" data-error hidden></div><div><button type="submit" class="btn btn--primary">保存设置</button></div></form>`);
    },
    products: ({ products }) => panel(`商品 · ${products.length}`, table(['商品', '价格', '库存 / 排队', '限购', '状态', '操作'], products.map(p => `<tr data-key="${esc(p.id)}">
        <td><div class="cell-main">${esc(p.name)}</div><div class="cell-sub">${esc(productTerms(p))}</div></td><td class="num">${yuan(p.price)}<div class="cell-sub">返利 ${p.rebateBp < 0 ? '默认' : percent(p.rebateBp)}</div></td>
        <td class="num">${p.effect === 'exclusive' ? `${p.stock} / ${p.waiting}` : '—'}</td><td>${p.maxPerUser || '不限'}</td><td>${badge(p.listed ? ['已上架', 'success'] : ['未上架', 'neutral'])}</td>
        <td><div class="row-actions">${button(`data-product="${esc(p.id)}"`, '编辑')}</div></td></tr>`), '还没有商品'), button('data-product=""', '新建商品', 'btn--primary')),
    orders: ({ orders, next }) => panel('订单', table(['订单', '用户', '商品', '实付', '状态', '账号', '操作'], orders.map(orderRow)) + more(next),
      `<select class="select select--sm" id="order-filter" aria-label="订单状态">${orderFilters.map(([id, name]) => `<option value="${id}" ${id === orderFilter ? 'selected' : ''}>${name}</option>`).join('')}</select>`),
    topups: ({ topups }) => panel('充值单', table(['充值单', '用户', '金额', '状态', '支付单号', '操作'], topups.map(topupRow)) + more(topups.length === 50 && 50),
      `<label class="checkbox-row"><input type="checkbox" id="topup-attention" ${attention ? 'checked' : ''}><span>只看待核对</span></label>`),
    entries: ({ entries }) => panel('全部流水', `<div id="entry-list">${entriesTable(entries, nameOf)}</div>${more(entries.length === 50 && entries.at(-1).id)}`),
    invites: ({ invites, groups }) => panel(`邀请码 · ${invites.length}`, table(['邀请码', '归属', '已用 / 上限', '有效期', '价格组', '状态', '操作'], invites.map(v => `<tr data-key="${esc(v.code)}">
        <td class="mono">${esc(v.code)} ${button(`data-copy="${esc(v.code)}"`, '复制')}</td><td>${esc(v.owner || '官方')}<div class="cell-sub">${esc(v.note || '')}</div></td><td class="num">${v.used} / ${v.maxUses || '不限'}</td>
        <td>${v.expiresAt ? esc(fmtDateTime(v.expiresAt)) : '长期'}</td><td>${esc(groups.find(g => g.id === v.priceGroup)?.name || '—')}</td>
        <td>${badge({ active: ['启用', 'success'], disabled: ['停用', 'neutral'], replaced: ['已更换', 'neutral'] }[v.status] || ['未知', 'neutral'])}</td>
        <td><div class="row-actions">${v.status === 'replaced' ? '' : button(`data-invite="${esc(v.code)}"`, '编辑')}</div></td></tr>`), '还没有邀请码。没有可用的邀请码时，新用户无法注册'), button('data-invite=""', '新建邀请码', 'btn--primary')),
    groups: ({ groups, products }) => panel(`价格组 · ${groups.length}`, table(['价格组', '成员', '固定价格', '操作'], groups.map(g => `<tr data-key="${esc(g.id)}"><td class="cell-main">${esc(g.name)}</td><td class="num">${g.members}</td>
        <td>${Object.entries(g.prices).map(([id, price]) => `<div>${esc(products.find(p => p.id === id)?.name || id)} <span class="num">${yuan(price)}</span></div>`).join('') || '—'}
          ${g.missing?.length ? `<div class="cell-error">续费仍按普通价：${esc(g.missing.join('、'))}</div>` : ''}</td>
        <td><div class="row-actions">${button(`data-group="${esc(g.id)}"`, '编辑')}${button(`data-members="${esc(g.id)}"`, '成员')}${button(`data-delete-group="${esc(g.id)}"`, '删除', 'btn--ghost-danger')}</div></td></tr>`),
      '还没有价格组'), button('data-group=""', '新建价格组', 'btn--primary')),
    users({ users, groups }) {
      const q = userSearch.toLowerCase(), list = users.filter(u => !q || `${u.name} ${u.id} ${u.inviteCode || ''}`.toLowerCase().includes(q));
      return panel(`用户余额 · ${list.length}`, table(['用户', '充值余额', '返利余额', '价格组', '邀请来源', '操作'], list.map(u => `<tr data-key="${esc(u.id)}"><td><div class="cell-main">${esc(u.name)}</div><div class="cell-sub">${esc(fmtDate(u.createdAt))} 开通</div></td>
        <td class="num">${yuan(u.cash)}</td><td class="num">${yuan(u.bonus)}</td><td>${esc(groups.find(g => g.id === u.group)?.name || '普通价')}</td>
        <td>${u.inviteCode ? `<span class="mono">${esc(u.inviteCode)}</span><div class="cell-sub">${esc(u.invitedBy ? nameOf(u.invitedBy) : '官方')}</div>` : '—'}</td>
        <td><div class="row-actions">${button(`data-adjust="${esc(u.id)}"`, '调整余额')}${button(`data-ledger="${esc(u.id)}"`, '流水')}</div></td></tr>`), '没有匹配的用户'),
      `<input class="input input--search" id="shop-user-search" type="search" placeholder="搜索用户或邀请码" value="${esc(userSearch)}">`);
    },
    alerts: ({ alerts }) => panel('安全与资金告警', table(['最近一次', '类型', '对象', '说明', '次数', '状态'], alerts.map(a => `<tr data-key="${esc(a.id)}"><td class="num muted">${esc(fmtDateTime(a.lastAt))}</td><td class="cell-main">${esc(alertNames[a.kind] || a.kind)}</td>
        <td class="mono">${esc(nameOf(a.subject))}</td><td>${esc(a.detail)}</td><td class="num">${a.count}</td><td>${badge(a.seen ? ['已读', 'neutral'] : ['未读', 'warn'])}</td></tr>`), '暂无告警'),
      alerts.some(a => !a.seen) ? button('data-alerts-seen', '全部标为已读') : ''),
  };
  const more = next => next ? `<div class="shop-more">${button(`data-more="${next}"`, '更多')}</div>` : '';

  const after = {
    overview() {
      const form = $('#shop-settings'), error = $('[data-error]', form), btn = $('[type="submit"]', form);
      const daily = $('[data-reissue]', form), reissue = $('#set-reissue');
      (reissue.onchange = () => { daily.hidden = !reissue.checked; })();
      form.onsubmit = async (event) => {
        event.preventDefault();
        if (btn.disabled) return;
        const body = { paused: $('#set-paused').checked, rebateBp: parsePercent($('#set-rebate').value), rebateDays: Number($('#set-days').value), topupMin: parseYuan($('#set-min').value), topupMax: parseYuan($('#set-max').value),
          autoReissue: reissue.checked, autoReissueDaily: Number($('#set-reissue-daily').value) };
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

  /** build returns the request body, or throws what is wrong with the form. */
  function edit(title, bodyHTML, { confirm = '保存', danger = false, message, build = () => ({}), send, ready, repeatable = false }) {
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
      const outcome = await dialogs.runPending(attempt, repeatable ? { verify: async () => {
        // The request carries its own number, so repeating it is safe.
        try { await attempt(); return { adopted: true, committed: true }; } catch (err) {
          return { adopted: err.status >= 400 && err.status < 500 && err.status !== 408, committed: false };
        }
      } } : { verify: async () => { await load(); return { adopted: true, committed: true }; } });
      if (result === undefined) {
        if (outcome?.uncertain) toast('操作结果待核对，请查看最新列表后再决定是否重试', 'error');
        return;
      }
      const text = typeof message === 'function' ? message(result) : message;
      if (text) toast(text, 'success');
      load();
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
      <label class="checkbox-row" data-queue><input type="checkbox" id="p-queue" ${!p || p.allowQueue ? 'checked' : ''}><span>无货时允许付款排队</span></label>
      <label class="checkbox-row"><input type="checkbox" id="p-listed" ${p?.listed ? 'checked' : ''}><span>上架</span></label>
      <label class="checkbox-row" id="p-keep-row" hidden><input type="checkbox" id="p-keep" checked><span>现有用户保留原价</span></label>`, {
      message: '商品已保存', send: body => api.shopChange('POST', '/products', body),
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
    openModal('订单 · ' + o.name, `<dl class="shop-sum"><div><dt>订单号</dt><dd class="mono">${esc(o.id)}</dd></div><div><dt>用户</dt><dd>${esc(o.tenantName)}</dd></div><div><dt>状态</dt><dd>${badge(orderStatus(o))}</dd></div>
        <div><dt>实付</dt><dd>${yuan(o.cash)} 充值余额 + ${yuan(o.bonus)} 返利余额</dd></div>${detail.refund ? `<div><dt>现在退款</dt><dd>${yuan(detail.refund.cash)} + ${yuan(detail.refund.bonus)}</dd></div>` : ''}
        ${o.cardEmail ? `<div><dt>账号</dt><dd>${esc(o.cardEmail)}</dd></div>` : ''}${o.endsAt ? `<div><dt>到期</dt><dd>${esc(fmtDateTime(o.endsAt))}</dd></div>` : ''}
        ${o.parentId ? `<div><dt>续费自</dt><dd class="mono">${esc(o.parentId)}</dd></div>` : ''}${o.renewalId ? `<div><dt>续费单</dt><dd class="mono">${esc(o.renewalId)}</dd></div>` : ''}</dl>
      <h3 class="field__label">处理记录</h3><ul class="shop-events">${detail.events.map(e => `<li><span class="num muted">${esc(fmtDateTime(e.at))}</span> ${esc(e.status === 'queued' ? '等待交付' : orderStatus({ ...o, status: e.status, reissue: false })[0])}
        ${e.note ? ` · ${esc(e.note)}` : ''}</li>`).join('')}</ul>`,
    '<button type="button" class="btn" data-modal-cancel>关闭</button>' + actions.map(a => `<button type="button" class="btn ${a === 'complete' || a === 'reissue' || a === 'answer' ? 'btn--primary' : 'btn--ghost-danger'}" data-order-action="${a}">${actionText[a][0]}</button>`).join(''));
    for (const btn of document.querySelectorAll('[data-order-action]')) btn.onclick = () => {
      const act = btn.dataset.orderAction, [name, done, text] = actionText[act];
      edit(name + ' · ' + o.tenantName, `<p>${esc(text)}${act === 'refund' && detail.refund ? ` 预计退回 ${yuan(detail.refund.cash + detail.refund.bonus)}${renewal ? `，其中取消续费退回 ${yuan(renewal.cash + renewal.bonus)}` : ''}。` : ''}</p>${field('o-note', act === 'answer' ? '回复内容' : '处理说明', input('o-note', '', 'maxlength="200"'), act === 'answer' ? '用户会看到' : '记录在订单里')}`, {
        confirm: name, danger: act === 'refund' || act === 'cancel', message: done, build: form => ({ note: value(form, 'o-note').trim(), ...(act === 'answer' && { helpNo: o.helpNo }), ...(act === 'reissue' && { cardId: o.cardId }) }),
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

  function editInvite(v) {
    const mine = v?.tenantId;
    edit(v ? '编辑邀请码 ' + v.code : '新建邀请码', `${v ? '' : field('i-owner', '归属', `<select class="select" id="i-owner"><option value="">官方邀请码（不产生返利）</option>${(snapshot()?.tenants || []).filter(t => !t.isAdmin).map(t =>
        `<option value="${esc(t.id)}">${esc(t.name)}</option>`).join('')}</select>`, '为用户新建会替换其原邀请码，已有邀请关系不变')}
      ${field('i-note', '备注', input('i-note', v?.note, 'maxlength="100"'))}
      <div class="form-grid">${field('i-max', '人数上限', input('i-max', v?.maxUses || 0, 'type="number" min="0"'), '0 为不限')}${field('i-end', '有效期至', input('i-end', v?.expiresAt ? localDay(v.expiresAt) : '', 'type="date"'), '留空为长期')}</div>
      ${mine ? '' : field('i-group', '注册后加入价格组', `<select class="select" id="i-group"><option value="">不加入</option>${data.groups.map(g => `<option value="${esc(g.id)}" ${g.id === v?.priceGroup ? 'selected' : ''}>${esc(g.name)}</option>`).join('')}</select>`, '绑定价格组时，必须设置人数上限和有效期')}
      ${v ? `<label class="checkbox-row"><input type="checkbox" id="i-on" ${v.status === 'active' ? 'checked' : ''}><span>启用</span></label>` : ''}`, {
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
      <div class="field"><span class="field__label">固定价格（元）</span><span class="field__hint">留空的商品按普通价</span></div>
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
      ${field('m-before', '或加入此日期及之前注册的全部用户', input('m-before', '', 'type="date"'), '已经在其他价格组的用户不受影响')}<p class="field__hint">移出后，之后的购买按普通价，已有订单不变。</p>`, {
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
    else if (set.order) openOrder(find('orders', 'id', set.order));
    else if (set.adjust) adjust(find('users', 'id', set.adjust));
    else if (set.ledger) ledger(find('users', 'id', set.ledger));
    else if ('invite' in set) editInvite(find('invites', 'code', set.invite));
    else if ('group' in set) editGroup(find('groups', 'id', set.group));
    else if (set.members) editMembers(find('groups', 'id', set.members));
    else if (set.copy) copyFrom(btn, set.copy);
    else if (set.deleteGroup) {
      const g = find('groups', 'id', set.deleteGroup);
      edit('删除价格组', `<p>删除「${esc(g.name)}」。${g.members} 名成员之后按普通价购买，已有订单不变。</p>`, { confirm: '删除', danger: true, message: '价格组已删除', send: () => api.shopChange('DELETE', '/groups/' + encodeURIComponent(g.id)) });
    } else if (set.refundTopup) {
      const t = find('topups', 'no', set.refundTopup);
      edit('原路退款 · ' + yuan(t.amount), `<p>只支持全额退回支付宝，且这笔金额须仍在 ${esc(t.tenantName)} 的充值余额中。</p>${field('r-reason', '原因', input('r-reason', '', 'maxlength="200"'))}`, {
        confirm: '退款', danger: true, message: r => r.status === 'refunded' ? '已退款' : '退款结果不明确，金额已冻结，请到支付后台核对',
        build(form) { const reason = value(form, 'r-reason').trim(); if (!reason) throw new Error('请填写原因'); return { reason }; },
        send: body => api.shopChange('POST', `/topups/${encodeURIComponent(t.no)}/refund`, body),
      });
    } else if (set.refundResult) {
      const t = find('topups', 'no', set.refundResult);
      edit('确认退款结果', `<p>请先在支付后台核对充值单 <span class="mono">${esc(t.no)}</span>（${yuan(t.amount)}）。</p>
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
    const path = { orders: `/orders?limit=50&status=${orderFilter}&before=${from}`, topups: `/topups?limit=50&offset=${from}${attention ? '&attention=1' : ''}`, entries: `/entries?limit=50&before=${from}` }[at];
    const before = data, page = await api.shopAdmin(path);
    if (view !== at || !btn.isConnected) return;
    if (data !== before) { load(); return; } // the list was read again meanwhile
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
    reset() { requests.abort(); view = 'overview'; data = undefined; orderFilter = userSearch = ''; attention = false; unseen = 0; publish(); },
    open(name) { view = name; if ($('#shop-admin')) load(); },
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
