// Buying together as the customer sees it. Everything a page says about a team comes
// from the server, only the clock runs here.
import { esc, fmtDateTime } from './format.js';
import { yuanShort } from './levels.js';
import { menu, menuItem } from './menu.js';

const plans = { plus: 'Plus', pro: 'Pro' };
const planOf = t => plans[t.plan] || t.name;

/** The code is behind the #, which a browser sends to nobody. */
export const teamLink = (code, origin = location.origin) => `${origin}/#group=${encodeURIComponent(code)}`;
export function teamFrom(hash) {
  const code = (new URLSearchParams(String(hash).replace(/^#/, '')).get('group') || '').toUpperCase();
  return /^[A-HJKMNP-Z2-9]{12}$/.test(code) ? code : '';
}
export const missing = t => Math.max(0, t.need - t.people.length);
/** What somebody forwards to friends. No other price is in it: theirs may differ. */
export const teamText = (t, origin) => `一起买 ${planOf(t)} 独享账号，${t.days} 天，${t.need} 人拼团每人 ${yuanShort(t.price)}，还差 ${missing(t)} 人：\n${teamLink(t.code, origin)}`;

/** Phones have a window to send something, everywhere else it is copied. */
export const canShare = () => !!globalThis.navigator?.share && !!globalThis.matchMedia?.('(pointer: coarse)').matches;
const shareWord = () => canShare() ? '发给朋友' : '复制链接';

export function clockText(ms) {
  const s = Math.max(0, Math.ceil(ms / 1000)), two = n => String(n).padStart(2, '0');
  return `${two(Math.floor(s / 3600))}:${two(Math.floor(s / 60) % 60)}:${two(s % 60)}`;
}
/** Counts down by itself, see tickTeams. */
const left = (t, now, cls = '') => `<span class="num${cls && ' ' + cls}" data-ends="${esc(t.endsAt)}">${clockText(Date.parse(t.endsAt) - now)}</span>`;
/** Returns true as long as one of them has reached 0, until it is drawn anew. */
export function tickTeams(root, now) {
  let over = false;
  for (const el of root.querySelectorAll('[data-ends]')) {
    const ms = Date.parse(el.dataset.ends) - now, text = clockText(ms);
    if (el.textContent !== text) el.textContent = text;
    over ||= ms <= 0;
  }
  return over;
}
/** The time is up, but the server has not said yet what became of it. */
export const ended = (t, now) => t.status === 'waiting' && (!!t.closing || Date.parse(t.endsAt) <= now);

/** One circle for each place: who has paid, and what is still free. */
export function seats(t, kind = '') {
  const named = !kind;
  return `<ul class="seats${kind === 'small' ? ' seats--small' : ''}" aria-label="${t.need} 人团，已有 ${t.people.length} 人">${Array.from({ length: t.need }, (_, i) => {
    const who = t.people[i];
    return who ? `<li class="seat${who.me ? ' seat--me' : ''}"><span class="seat__face" aria-hidden="true">${esc([...who.name][0] || '')}</span>${named ? `<span class="seat__name">${who.me ? '你' : '朋友'}</span>` : ''}</li>`
      : `<li class="seat seat--free"><span class="seat__face" aria-hidden="true"></span>${named ? '<span class="seat__name">空位</span>' : ''}</li>`;
  }).join('')}</ul>`;
}

const chevron = '<svg class="icon" aria-hidden="true"><use href="#i-chevron"></use></svg>';
const what = t => `${plans[t.plan] ? `${plans[t.plan]} 独享账号` : t.name}，${t.days} 天`;
export const teamsLink = `<button type="button" class="link-btn" data-go="teams"><span>我的拼团</span>${chevron}</button>`;

/** On the card of a product: start a team, or go to the one that waits. */
export function teamOffer(p, teams = [], now = 0) {
  const mine = teams.find(t => t.productId === p.id);
  if (mine) return `<button type="button" class="offer" data-team="${esc(mine.code)}"><span>${ended(mine, now) ? '拼团正在确认结果' : `拼团还差 ${missing(mine)} 人`}</span>${chevron}</button>`;
  return p.team ? `<button type="button" class="offer" data-team-new="${esc(p.id)}"><span>${p.team.need} 人拼团</span><strong class="num">${yuanShort(p.team.price)}</strong>${chevron}</button>` : '';
}

/** The team that ends first, above the shop. */
export const teamLine = (t, now) => t ? `<div class="renew-line team-line" data-key="team">${seats(t, 'small')}<strong>${esc(planOf(t))} 拼团${ended(t, now) ? '正在确认结果' : `还差 ${missing(t)} 人`}</strong>${ended(t, now) ? '' : `<span class="row-note">剩 ${left(t, now)}</span>
    <button type="button" class="btn btn--primary" data-team-share="${esc(t.code)}">${shareWord()}</button>`}${teamsLink}</div>` : '';

/** What makes up the price in a team, above the price itself. */
export const teamParts = d => d.base > d.price ? [[d.baseName, d.base], ['拼团优惠', d.price - d.base]] : [];

/**
 * One team. order is that of this user, once there is one. paid is what somebody has
 * paid with Alipay for a place that was gone by then.
 */
export function teamPage(t, { now, order, paid = 0 }) {
  const closing = ended(t, now), wait = t.status === 'waiting' && !closing, gone = !t.in;
  const alone = t.own ? `<button type="button" class="btn btn--lg" data-team-alone="${esc(t.productId)}">单独买 ${yuanShort(t.own)}</button>` : '';
  const again = text => `<button type="button" class="btn btn--primary btn--lg" data-team-again="${esc(t.productId)}">${text}</button>`;
  const back = wait ? '' : paid ? `你付的 <strong>${yuanShort(paid)}</strong> 在余额里` : '';
  let title, note, act = '';
  if (closing) {
    title = '时间到了';
    note = '正在确认结果';
    if (t.in) act = '<button type="button" class="btn btn--lg" data-team-leave>退出拼团</button>';
  }
  else if (wait) {
    title = `还差 ${missing(t)} 人`;
    note = `剩 ${left(t, now, 'team__left')}，没凑够自动退回 ${yuanShort(t.price)}`;
    if (t.in) act = `<button type="button" class="btn btn--primary btn--lg" data-team-share="${esc(t.code)}">${canShare() ? '发给朋友' : '复制链接发给朋友'}</button>${menu('team', '更多操作', menuItem('data-team-leave', '退出拼团', { danger: true }), { cls: 'btn btn--lg btn--icon' })}`;
    else if (t.deal) act = `<button type="button" class="btn btn--primary btn--lg" data-team-join>参团 ${yuanShort(t.deal.price)}</button>`;
    else { note = '你的价格更低，不用拼团'; act = `<button type="button" class="btn btn--primary btn--lg" data-team-alone="${esc(t.productId)}">购买 ${yuanShort(t.own)}</button>`; }
  } else if (t.status === 'done' && t.in) {
    title = '拼成了';
    const queued = order?.status === 'queued';
    note = queued ? `补货后交付${order.ahead ? `，前面还有 ${order.ahead} 单` : ''}` : order?.cardEmail && order.status === 'active' ? `你的账号 <strong>${esc(order.cardEmail)}</strong>` : '';
    act = order?.status === 'active' ? '<button type="button" class="btn btn--primary btn--lg" data-go="service">去使用</button>' : '<button type="button" class="btn btn--lg" data-go="orders">看订单</button>';
  } else if (t.status === 'done') {
    title = '这个团满了';
    note = back;
    act = again('自己开一团') + alone;
  } else if (gone) {
    title = '这个团结束了';
    note = back;
    act = again('自己开一团') + alone;
  } else {
    title = t.ended ? '拼团已结束' : '没拼成';
    note = `<strong>${yuanShort(t.price)}</strong> 已退回余额`;
    act = again('再开一团') + alone;
  }
  return `<div class="band"><div class="wrap lead team">${t.in || t.left ? `<button type="button" class="link-btn page__back" data-go="teams">${chevron}<span>我的拼团</span></button>` : `<button type="button" class="link-btn page__back" data-go="shop">${chevron}<span>商店</span></button>`}
    <div class="team__in"><div class="team__main"><div class="lead__label">${esc(what(t))}</div><h1 class="team__title">${title}</h1>${note ? `<p class="team__note" data-key="note">${note}</p>` : ''}${act ? `<div class="lead__do" data-key="do">${act}</div>` : ''}</div>
    <div class="team__side">${seats(t, t.in ? '' : 'plain')}<p class="team__each">每人各得一个独享账号，各付 ${yuanShort(t.price)}</p></div></div></div></div>`;
}

/** The page somebody with a link sees before signing in. inWeChat: Alipay cannot be
 * opened there, so it is better to change the browser before typing anything. */
export function guestPage(t, { now, inWeChat = false }) {
  const closing = ended(t, now), wait = t.status === 'waiting' && !closing;
  const signs = '<button type="button" class="btn btn--lg btn--block" data-guest="login">已有账号，登录</button>';
  return `<div class="guest__card"><div class="guest__from">朋友邀请你一起买</div>
    <h1 class="guest__plan">${esc(planOf(t))}</h1><p class="guest__what">你自己的独享账号，用 ${t.days} 天</p>
    <div class="guest__price"><strong class="num">${yuanShort(t.price)}</strong>${t.list ? `<s class="num"><span class="sr-only">普通价 </span>${yuanShort(t.list)}</s>` : ''}<span>${t.need} 人拼团价</span></div>${seats(t, 'plain')}
    <div class="guest__state"><strong>${wait ? `还差 ${missing(t)} 人` : t.status === 'done' ? '这个团已经满了' : closing ? '时间到了，正在确认结果' : '这个团已经结束'}</strong>${wait ? `<span>剩 ${left(t, now)}</span>` : ''}</div>
    ${!wait ? `<div class="guest__do">${signs}</div>` : inWeChat ? `<div class="banner banner--info"><div class="banner__body">微信里打不开支付宝，请点右上角「⋯」，选「在浏览器打开」</div></div>
      <div class="guest__do"><button type="button" class="btn btn--primary btn--lg btn--block" data-guest="copy">复制链接</button></div>`
      : `<div class="guest__do"><button type="button" class="btn btn--primary btn--lg btn--block" data-guest="register">注册并参团</button>${signs}</div>
      <p class="guest__fine">没凑够 ${t.need} 人，${yuanShort(t.price)} 全额退回余额</p>`}</div>`;
}

/** What somebody registers for, above the form. */
export const joinCard = t => `<div class="join-what">${seats(t, 'small')}<div><strong>${esc(t.name)}</strong><span>${t.days} 天，还差 ${missing(t)} 人</span></div><span class="num">${yuanShort(t.price)}</span></div>`;

export function teamList(list, now, orders = []) {
  const row = (t) => {
    const wait = t.status === 'waiting' && !t.left, order = orders.find(o => o.id === t.order);
    const state = wait ? ended(t, now) ? '正在确认结果' : `还差 ${missing(t)} 人` : t.left ? '已退出' : t.status === 'done' ? order?.status === 'queued' ? '拼成了，等补货' : '拼成了' : t.ended ? '已结束' : '没拼成';
    return `<article class="team-row" data-key="${esc(t.id)}">${seats(t, 'small')}<div class="team-row__name"><div class="row-title">${esc(what(t))}</div><div class="row-note">${esc(fmtDateTime(t.at))} ${t.started ? '开团' : '参团'}</div></div>
      <div class="team-row__state${wait ? ' is-on' : ''}">${state}${wait && !ended(t, now) ? `<div class="row-note">剩 ${left(t, now)}</div>` : !wait && (t.left || t.status !== 'done') ? '<div class="row-note">已退回余额</div>' : ''}</div>
      <strong class="team-row__sum num${wait || t.status === 'done' && !t.left ? '' : ' is-idle'}">${yuanShort(t.price)}</strong>
      <div class="team-row__do">${wait && !ended(t, now) ? `<button type="button" class="btn btn--sm btn--primary" data-team-share="${esc(t.code)}">${shareWord()}</button>` : ''}<button type="button" class="btn btn--sm" data-team="${esc(t.code)}">查看</button></div></article>`;
  };
  return `<div class="wrap page"><button type="button" class="link-btn page__back" data-go="shop">${chevron}<span>商店</span></button><div class="page__head"><h1>我的拼团</h1></div>
    ${list.length ? `<div class="team-rows">${list.map(row).join('')}</div>` : '<div class="empty"><div class="empty__title">还没有拼团</div><button type="button" class="btn" data-go="shop">去商店</button></div>'}</div>`;
}
