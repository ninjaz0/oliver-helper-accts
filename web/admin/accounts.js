// The accounts of the console: one list for sold accounts and those of a pool,
// what needs a hand first, and on the right everything about the chosen one.
// Only HTML and decisions. app.js owns the data and what the buttons do.
import { exclusiveDevices, exclusivePlan } from '../exclusive.js';
import { accountFreshness } from '../freshness.js';
import { accountModeMeta, accountUse, dispatchModeMeta, esc, fmtDateTime, fmtPlan, fmtRelative, fmtRemaining, healthMeta, probeLevelLabel } from '../format.js';
import { cardWindows, fmtDay, forecastHTML, poolWindows, remains, small, urgent } from '../home.js';
import { openLogins } from './card-logins.js';

const HOUR = 3600000;
const at = clock => typeof clock === 'number' ? clock : clock.now();
const statusWords = { pending: '待授权', needs_relogin: '登录失效', renewing: '正在恢复登录', ready: '可分配', assigned: '已分配', expired: '已到期', unverified: '未登录过', fault: '登录异常' };
export const exclusiveStatusLabel = status => statusWords[status] || '待核对';
const button = (attrs, text, cls = '') => `<button type="button" class="btn ${cls}" ${attrs}>${text}</button>`;
const off = held => held ? ' disabled' : '';
const act = (name, id) => `data-exclusive="${name}" data-id="${esc(id)}"`;

function sold(a, ctx) {
  const user = ctx.users.get(a.tenantId), now = at(ctx.clock), using = exclusiveDevices(a, ctx.devices).length;
  const since = Date.parse(a.quotaUpdatedAt) || Date.parse(a.createdAt) || 0;
  const unread = !!a.quotaFailed && ['assigned', 'ready'].includes(a.status);
  const wrong = a.status === 'needs_relogin' || a.signinLost ? '登录失效' : a.status === 'fault' ? '登录异常' : unread && now - since > HOUR ? '读不到额度' : '';
  const windows = ['assigned', 'ready'].includes(a.status) ? cardWindows(a, ctx.clock) : [];
  const readable = !!a.serverLogin || openLogins(a).length > 0;
  const action = ctx.checks.has(a.id) ? ['disabled', '读取中…'] : a.status === 'needs_relogin' ? [act('authorize', a.id), '重新授权'] : a.status === 'pending' ? [act('authorize', a.id), '继续授权']
    : a.status === 'fault' ? [act('manage', a.id), '修改资料'] : a.canMove ? [act('move', a.id), '转入号池'] : a.signinLost ? [act('manage', a.id), '资料与登录'] : wrong && readable ? [act('check', a.id), '重试'] : null;
  return { key: 'exclusive:' + a.id, id: a.id, kind: 'exclusive', raw: a, email: a.email, note: a.note || '', plan: exclusivePlan(a), wrong, action,
    state: a.status, group: a.status === 'ready' ? 'ready' : a.status === 'assigned' ? 'assigned' : a.status,
    who: a.tenantId ? user?.name || user?.username || '已分配' : '', assign: !!a.canAssign && a.status !== 'expired', checking: ctx.checks.has(a.id),
    windows, told: wrong === '读不到额度' && windows.some(w => w.old), quiet: ['assigned', 'ready'].includes(a.status) ? '' : exclusiveStatusLabel(a.status),
    term: a.status === 'expired' ? fmtDay(a.endsAt, at(ctx.clock)) : a.endsAt ? remains(a.endsAt, ctx.clock, '剩 ') : a.tenantId ? '已暂停计时' : `交付后 ${a.serviceDays} 天`, soon: a.status !== 'expired' && urgent(a.endsAt, ctx.clock),
    ends: Date.parse(a.endsAt) || Infinity, created: a.createdAt || '', using, readable,
    lapsed: a.mailGone && a.status !== 'expired' ? '取码网站已停用' : '', words: [a.email, a.displayName, a.note, a.planType, '独享', exclusiveStatusLabel(a.status), wrong, user?.name, user?.username] };
}

function pooled(a, ctx) {
  const health = accountFreshness(a, ctx.clock).healthStatus, now = at(ctx.clock);
  const names = (a.poolIds || []).map(id => ctx.pools.get(id)?.name || id);
  const renewable = a.refreshOwner === 'server' && a.hasRefreshToken && ['idle', 'shared'].includes(a.mode);
  const lapsing = !!a.atExpiresAt && Date.parse(a.atExpiresAt) - now < 3 * HOUR;
  const lost = ['needs_relogin', 'lease_lost'].includes(a.mode);
  const wrong = a.mode === 'lease_lost' ? '已失联' : a.mode === 'needs_relogin' || health === 'auth_invalid' ? '登录失效' : health === 'banned' ? '已被封禁' : lapsing ? '登录快过期' : '';
  const used = a.activeGrants > 0 ? a.dispatchMode === 'lease' ? '租用中' : a.activeGrants > a.activeUsers ? `${a.activeUsers} 人 ${a.activeGrants} 台在用` : `${a.activeUsers} 人在用` : '';
  return { key: 'pool:' + a.id, id: a.id, kind: 'pool', raw: a, email: a.email || a.label, note: a.email && a.label && a.label !== a.email ? a.label : '', plan: fmtPlan(a.planType), wrong,
    action: lost ? [`data-acc-reauth="${esc(a.id)}"`, '重新登录'] : wrong === '登录快过期' && renewable ? [`data-acc-refresh="${esc(a.id)}"`, '续期'] : null,
    state: accountUse(a), group: accountUse(a), who: [names.join('、') || '不在号池里', used].filter(Boolean).join('，'), assign: false, windows: poolWindows(a, ctx.clock),
    quiet: health === 'rate_limited' ? '限流中' : '', term: a.atExpiresAt ? remains(a.atExpiresAt, ctx.clock, '剩 ') : '—', soon: lapsing, ends: Date.parse(a.atExpiresAt) || Infinity, created: a.createdAt || '', renewable, lost, names, used,
    words: [a.label, a.email, a.planType, '号池', a.chatgptAccountId, accountModeMeta(accountUse(a)).label, dispatchModeMeta(a.dispatchMode).label, a.healthStatus && healthMeta(health).label, a.healthStatus && healthMeta(a.healthStatus).label, wrong, ...names] };
}

export function accountItems(snap, { clock = Date, checks = new Map() } = {}) {
  const ctx = { clock, checks, devices: snap.devices || [], users: new Map((snap.tenants || []).map(t => [t.id, t])), pools: new Map((snap.pools || []).map(p => [p.id, p])) };
  return [...(snap.exclusiveAccounts || []).map(a => sold(a, ctx)), ...(snap.accounts || []).map(a => pooled(a, ctx))];
}

export const accountStates = { all: '全部状态', alert: '要处理', ready: '可分配', assigned: '已分配', idle: '号池空闲', shared: '号池使用中', leased: '单台租用' };

/** scope: all, exclusive or pool. */
export function chooseAccounts(items, { scope = 'all', filter = 'all', search = '', sort = '' }, matches) {
  const list = items.filter(i => (scope === 'all' || i.kind === scope) && (filter === 'all' || (filter === 'alert' ? !!i.wrong : i.group === filter)) && matches(search, i.words));
  return sort === 'expiry' ? list.sort((a, b) => a.ends - b.ends) : list;
}

function row(i, chosen) {
  const middle = i.wrong && !i.told ? `<td colspan="2"><div class="acc-wrong"><span class="is-wrong">${esc(i.wrong)}</span>${i.action ? button(i.action[0], i.action[1], 'btn--sm') : ''}</div></td>`
    : i.quiet || !i.windows.length ? `<td colspan="2"><div class="acc-wrong"><span>${esc(i.quiet || '还没有读数')}</span>${i.action ? button(i.action[0], i.action[1], 'btn--sm') : ''}</div></td>`
      : i.windows.some(w => !['5 小时', '本周'].includes(w.name))
        ? `<td colspan="2">${i.windows.map(small).join('')}</td>`
        : ['5 小时', '本周'].map(name => {
          const window = i.windows.find(w => w.name === name);
          return `<td>${window ? small(window) : ''}</td>`;
        }).join('');
  return `<tr data-key="${esc(i.key)}" data-account-row="${esc(i.id)}" class="acc-row${chosen ? ' is-chosen' : ''}">
    <td><button type="button" class="acc-open" data-account-open="${esc(i.key)}" aria-pressed="${chosen}"><span class="acc-mail">${esc(i.email)}</span></button>${i.raw.hideInfo ? `<span class="acc-note">已隐藏 · ${esc(i.raw.displayName)}</span>` : ''}${i.told ? `<span class="acc-note is-warn">${esc(i.wrong)}${i.note ? `<span class="muted"> · ${esc(i.note)}</span>` : ''}</span>` : i.note ? `<span class="acc-note">${esc(i.note)}</span>` : ''}${i.lapsed ? `<span class="acc-note is-warn">${i.lapsed}</span>` : ''}</td>
    <td class="acc-plan">${esc(i.plan)}</td><td class="acc-who">${i.who ? esc(i.who) : i.assign ? button(act('assign', i.id) + off(i.checking), '分配', 'btn--sm') : '—'}</td>
    ${middle}<td class="acc-term${i.soon ? ' is-warn' : ''}">${esc(i.term)}</td></tr>`;
}

const heads = '<thead><tr><th><span class="sr-only">账号</span></th><th><span class="sr-only">套餐</span></th><th>谁在用</th><th>5 小时</th><th>本周</th><th>有效期</th></tr></thead>';
export function accountList(items, chosen, { empty = '没有匹配的账号' } = {}) {
  if (!items.length) return `<div class="empty"><div class="empty__title">${empty}</div></div>`;
  const wrong = items.filter(i => i.wrong), fine = items.filter(i => !i.wrong);
  const group = (name, list) => list.length ? `<tbody data-key="${name}"><tr class="acc-group"><th colspan="6" scope="rowgroup">${name} ${list.length}</th></tr>${list.map(i => row(i, i.key === chosen)).join('')}</tbody>` : '';
  return `<table class="accounts">${heads}${group('要处理', wrong)}${group('正常', fine)}</table>`;
}

const fact = (name, value, attrs = '') => value ? `<div class="fact"><span>${name}</span>${attrs ? `<button type="button" class="fact__go" ${attrs}>${value}<svg class="icon" aria-hidden="true"><use href="#i-chevron"></use></svg></button>` : `<span>${value}</span>`}</div>` : '';
const op = (icon, attrs, text, danger = false) => `<button type="button" class="menu__item${danger ? ' menu__item--danger' : ''}" ${attrs}><svg class="icon" aria-hidden="true"><use href="#${icon}"></use></svg><span>${text}</span></button>`;
const reading = (i, updated, now) => i.windows.length ? `<div class="detail__windows">${i.windows.map(w => `<div>${small(w)}<div class="row-note">${w.resetAt ? `${esc(fmtDay(w.resetAt, now))} 重置` : ''}</div>${forecastHTML(w)}</div>`).join('')}</div>${updated ? `<div class="row-note">${esc(fmtDateTime(updated))} 读取${i.windows.some(w => w.old) ? `，${esc(fmtRelative(updated, now))}` : ''}</div>` : ''}` : '';

function soldDetail(i, { clock, busy, chart }) {
  const a = i.raw, own = openLogins(a), lost = own.filter(l => l.state === 'broken').length, now = at(clock), over = a.status === 'expired';
  const main = i.action && (i.wrong || a.canMove || a.status === 'pending') ? button(i.action[0], i.action[1], 'btn--primary btn--block') : i.assign ? button(act('assign', a.id) + off(busy), '分配', 'btn--primary btn--block') : '';
  const note = a.loginNote || (i.wrong === '读不到额度' ? a.quotaError : '');
  return `${i.wrong || a.status === 'pending' ? `<div class="detail__wrong"><strong><span class="dot ${i.wrong ? 'dot--revoked' : 'dot--offline'}"></span>${esc(i.wrong || i.quiet)}</strong>${note ? `<p>${esc(note)}</p>` : ''}${main}</div>` : main ? `<div class="detail__main">${main}</div>` : ''}
    ${i.wrong && !i.told ? '' : chart(i) || reading(i, a.quotaUpdatedAt, now)}${!i.wrong && a.quotaFailed ? `<p class="is-warn">${esc(a.quotaError)}</p>` : ''}${!i.wrong && a.loginNote && a.status !== 'pending' ? `<p class="row-note">${esc(a.loginNote)}</p>` : ''}
    <div class="facts">${fact('用户看到', esc(a.displayName || ''))}${fact('备注', esc(i.note))}${fact('状态', i.wrong ? '' : esc(exclusiveStatusLabel(a.status)) + (a.status === 'ready' && !a.verifiedAt ? '，未登录过' : ''))}
      ${fact('用户', a.tenantId ? esc(i.who) : '还没分配', a.tenantId ? `data-tenant-edit="${esc(a.tenantId)}"` : '')}
      ${fact('有效期', a.endsAt ? esc(fmtDay(a.endsAt, now)) + (over ? '' : '，' + remains(a.endsAt, clock, '剩 ')) : esc(i.term))}
      ${fact('正在使用', i.using ? `${i.using} 台电脑` : '没有电脑')}
      ${fact('登录的电脑', `${own.length} 台${lost ? `，${lost} 台要重新登录` : ''}`, over ? '' : act('manage', a.id) + off(busy))}
      ${fact('取码渠道', i.lapsed && `<span class="is-warn">${i.lapsed}</span>`, act('manage', a.id) + off(busy))}
      ${fact('添加', esc(fmtDateTime(a.createdAt)))}</div>
    <div class="detail__ops">${over && !a.tenantId ? '' : op('i-key', act('manage', a.id) + off(busy), '资料与登录')}${!over && a.status !== 'pending' && i.readable ? op('i-refresh', act('check', a.id) + off(busy), busy ? '读取中…' : '刷新额度') : ''}
      ${op('i-finance', `data-fin="account" data-id="${esc(a.id)}"`, '账号收支')}${op('i-log', `data-account-log="${esc(a.id)}"`, '记录')}${op('i-trash', `data-acc-del="${esc(a.id)}"`, '删除', true)}</div>`;
}

function poolDetail(i, { clock, owner, chart }) {
  const a = i.raw, now = at(clock), fresh = accountFreshness(a, clock), health = fresh.healthStatus !== a.healthStatus ? '限流时间已过，等下次检测' : a.healthStatus ? healthMeta(a.healthStatus).label : '';
  const limit = a.healthStatus === 'rate_limited' && a.rateLimitResetAt ? '，' + fmtRemaining(a.rateLimitResetAt, now) : '';
  const main = i.action ? button(i.action[0], i.action[1], 'btn--primary btn--block') : '', why = [a.healthReason && a.healthStatus !== 'healthy' ? a.healthReason : '', a.lastError].filter(Boolean).join('。');
  return `${i.wrong ? `<div class="detail__wrong"><strong><span class="dot dot--revoked"></span>${esc(i.wrong)}</strong>${why ? `<p>${esc(why)}</p>` : ''}${main}</div>` : ''}
    ${chart(i) || reading(i, a.quotaUpdatedAt, now)}${!i.wrong && why ? `<p class="is-warn">${esc(why)}</p>` : ''}
    <div class="facts">${fact('备注', esc(i.note))}${fact('号池', esc(i.names.join('、') || '不在号池里'))}${fact('使用', esc(i.used || '没有人在用'))}${fact('方式', a.dispatchMode === 'lease' ? '同时只给一台电脑' : a.dispatchMode === 'share' ? '多人共用' : '还没设置')}
      ${fact('检测结果', health ? esc(health + limit) : '')}${fact('登录有效期', a.atExpiresAt ? `${esc(fmtDay(a.atExpiresAt, now))}，${esc(i.term)}` : '')}${fact('网络出口', esc(a.proxyUrl || ''))}</div>
    <div class="detail__ops">${op('i-refresh', `data-acc-usage="${esc(a.id)}"`, '刷新额度')}${op('i-check', `data-acc-probe="${esc(a.id)}"`, '完整检测')}${op('i-clock', `data-acc-refresh="${esc(a.id)}" ${i.renewable ? '' : 'disabled'}`, '续期登录')}
      <p class="row-note detail__note">刷新和检测可能触发自动换号</p>
      ${op('i-key', `data-acc-edit="${esc(a.id)}"`, '编辑')}${a.dispatchMode === 'share' ? op('i-budget', `data-budget-account="${esc(a.id)}"`, '个人额度') : ''}${op('i-finance', `data-fin="account" data-id="${esc(a.id)}"`, '账号收支')}${op('i-log', `data-account-log="${esc(a.id)}"`, '记录')}
      ${a.mode === 'leased' ? op('i-alert', `data-acc-lost="${esc(a.id)}"`, '标记失联', true) : ''}${op('i-trash', `data-acc-del="${esc(a.id)}"`, '删除', true)}</div>
    <details class="detail__more"><summary>排查信息</summary><div class="facts">${fact('登录版本', `第 ${esc(a.generation ?? 0)} 版${a.hasRefreshToken ? '' : '，不能自动续期'}`)}${fact('续期由', esc(owner(a.refreshOwner)))}
      ${fact('检测方式', esc(probeLevelLabel(a.healthProbeLevel) || ''))}${fact('检测时间', a.healthCheckedAt ? esc(fmtDateTime(a.healthCheckedAt)) : '')}${fact('返回代码', esc(a.healthCode || ''))}${fact('工作区编号', esc(a.chatgptAccountId || ''))}</div></details>`;
}

export function accountDetail(i, { clock = Date, checks = new Map(), owner = o => o, chart = () => '' } = {}) {
  if (!i) return '';
  const about = [i.plan, i.kind === 'exclusive' ? '独享' : '号池'].filter(Boolean).join('，');
  return `<header class="detail__head"><div><h2 tabindex="-1" id="detail-title">${esc(i.email)}</h2><div class="row-note">${esc(about)}</div></div>
      <button type="button" class="icon-btn detail__close" data-account-close aria-label="关闭"><svg class="icon"><use href="#i-close"></use></svg></button></header>
    ${i.kind === 'exclusive' ? soldDetail(i, { clock, busy: checks.has(i.id), chart }) : poolDetail(i, { clock, owner, chart })}`;
}
