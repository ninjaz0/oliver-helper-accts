// Coupons as the customer and the console show them. What a coupon takes off each
// product comes from the server, the best one first.
import { esc } from './format.js';
import { yuanShort } from './levels.js';

const DAY = 86400000;
const chevron = '<svg class="icon" aria-hidden="true"><use href="#i-chevron"></use></svg>';

/** The coupon to use for a product: a certain one, none for '', else the best. */
export const fitOf = (p, id) => id === undefined ? p.coupons?.[0] : p.coupons?.find(c => c.id === id);
/** What a product costs with it. */
export const costOf = (p, id) => fitOf(p, id)?.price ?? p.price;

/** The last day of a coupon. It ends at midnight, which is the day after already. */
export function untilText(iso, now) {
  const end = new Date(Date.parse(iso) - 1000), today = new Date(now), start = d => new Date(d).setHours(0, 0, 0, 0);
  const days = Math.round((start(end) - start(today)) / DAY);
  const time = end.getHours() === 23 && end.getMinutes() === 59 ? '' : ` ${String(end.getHours()).padStart(2, '0')}:${String(end.getMinutes()).padStart(2, '0')}`;
  return days === 0 ? `今天${time && time + ' '}到期` : days === 1 ? `明天${time && time + ' '}到期` : `${end.getFullYear() === today.getFullYear() || days < 180 ? '' : end.getFullYear() + ' 年 '}${end.getMonth() + 1} 月 ${end.getDate()} 日${time && time + ' '}到期`;
}
const dayText = iso => { const d = new Date(Date.parse(iso) - 1000); return `${d.getMonth() + 1} 月 ${d.getDate()} 日`; };

export const couponTerms = c => [c.min && `满 ${yuanShort(c.min)} 可用`, c.only?.length && `只限${c.only.join('、')}`].filter(Boolean).join('，');

const gone = { used: c => `${dayText(c.at)}用掉了`, expired: c => `${dayText(c.expiresAt)}过期了`, taken: () => '已收回', unlisted: c => `${c.only[0]} 已下架` };

export function ticket(c, now) {
  const off = gone[c.state], terms = off ? '' : couponTerms(c);
  return `<article class="ticket${off ? ' is-off' : ''}" data-key="${esc(c.id)}"><div class="ticket__sum num">${yuanShort(c.amount)}</div>
    <div class="ticket__body"><div class="ticket__name">${esc(c.name)}</div>${c.message ? `<p class="ticket__word">${esc(c.message)}</p>` : ''}
    <div class="row-note">${terms ? `<span>${esc(terms)}</span>` : ''}<span class="${!off && Date.parse(c.expiresAt) - now <= 3 * DAY ? 'is-warn' : ''}">${esc(off ? off(c) : untilText(c.expiresAt, now))}</span></div></div></article>`;
}

const usable = list => (list || []).filter(c => c.state === 'open');

/** The coupons at the top of the shop, three at most. Nothing without one to use. */
export function couponRow(list, now) {
  const open = usable(list);
  return open.length ? `<section class="tickets" data-key="coupons" aria-label="优惠券">${open.slice(0, 3).map(c => ticket(c, now)).join('')}${
    list.length > 1 ? `<button type="button" class="link-btn" data-coupons><span>全部</span>${chevron}</button>` : ''}</section>` : '';
}

export const redeemLink = `<button type="button" class="link-btn" data-redeem data-key="redeem"><span>兑换</span>${chevron}</button>`;

export function couponList(list, now) {
  const off = list.filter(c => c.state !== 'open'), group = items => `<div class="ticket-list">${items.map(c => ticket(c, now)).join('')}</div>`;
  return group(usable(list)) + (off.length ? `<h3 class="ticket-list__head">不能用的</h3>${group(off)}` : '');
}

/** The choice in a payment window. */
export const couponSelect = (p, list, chosen, now) => !p.coupons?.length ? '' : `<div class="field"><label class="field__label" for="buy-coupon">优惠券</label><select class="select" id="buy-coupon">${p.coupons.map((f) => {
  const c = list.find(c => c.id === f.id);
  return `<option value="${esc(f.id)}" ${f === chosen ? 'selected' : ''}>${esc([c?.name || '优惠券', `减 ${yuanShort(f.off)}`, c && untilText(c.expiresAt, now)].filter(Boolean).join(' · '))}</option>`;
}).join('')}<option value="" ${chosen ? '' : 'selected'}>这次不用</option></select></div>`;

/** Those the user has not been told about, and the one to tell them now. */
export const untold = list => usable(list).filter(c => c.tell);
export function couponNews(list, now) {
  const news = untold(list), c = news.find(c => c.tell === 'new') || news[0];
  if (!c) return '';
  return `<div class="wrap"><section class="level-up coupon-news" aria-label="优惠券"><div class="level-up__text"><strong>${c.tell === 'new' ? `收到一张 ${yuanShort(c.amount)} 优惠券` : `${yuanShort(c.amount)} ${esc(c.name)}${esc(untilText(c.expiresAt, now))}`}</strong>${c.tell === 'new' && c.message ? `<span>${esc(c.message)}</span>` : ''}</div>
    <button type="button" class="btn" data-coupon-use>去用</button>
    <button type="button" class="icon-btn" data-coupon-close aria-label="关闭"><svg class="icon" aria-hidden="true"><use href="#i-close"></use></svg></button></section></div>`;
}

// ---------- for the console ----------

export const wayNames = { code: '客户输口令领', signup: '注册时自动发', lapsed: '到期没续自动发', days: '用满天数自动发' };
export const wayText = k => ({ code: '输口令领', signup: '注册时自动发', lapsed: `到期 ${k.after} 天没续自动发`, days: `每用满 ${k.every} 天自动发` })[k.way];
/** What a new activity starts with, all in whole yuan and days. */
export const presets = {
  code: { name: '新年券', amount: 5, min: 50, days: 14, total: 100, perUser: 1 },
  signup: { name: '新人券', amount: 5, min: 50, days: 35 },
  lapsed: { name: '老客券', amount: 8, min: 50, days: 14, after: 3, again: 90 },
  days: { name: '满百天券', amount: 8, min: 50, days: 30, every: 100 },
};
export const couponText = c => [`减 ${yuanShort(c.amount)}`, couponTerms({ min: c.min, only: c.only || c.products?.map(p => p.name) })].filter(Boolean).join('，');

/** Who would not get the whole amount, because of the lowest price of a product. */
export const limitText = (v, one) => !v.users ? '' : `${one ? v.user : `有 ${v.users} 位客户减不满。最少的一位`}买「${v.product}」${v.off ? `只能减 ${yuanShort(v.off)}` : '减不了'}，再减就低于最低成交价`;
