import assert from 'node:assert/strict';
import { test } from 'node:test';
import { costOf, couponList, couponNews, couponRow, couponSelect, couponText, fitOf, limitText, presets, ticket, untilText, untold, wayText } from '../coupons.js';
import { priceParts } from '../levels.js';
import { orderCard, productCard } from '../shop.js';

const at = (y, m, d, h = 0, min = 0) => new Date(y, m - 1, d, h, min).toISOString(), now = +new Date(2026, 11, 26, 12);
const big = { id: 'a', name: '补偿券', message: '抱歉 <b>', amount: 1000, expiresAt: at(2027, 1, 26), state: 'open', tell: 'new' };
const small = { id: 'b', name: '新人券', amount: 500, min: 5000, only: ['Plus 续费'], expiresAt: at(2026, 12, 28), state: 'open', tell: 'soon' };
const plus = { id: 'p', name: 'Plus 独享账号', effect: 'exclusive', plan: 'plus', days: 28, price: 6800, stock: 1, allowQueue: true, ownName: '普通价', coupons: [{ id: 'a', off: 1000, price: 5800 }, { id: 'b', off: 500, price: 6300 }] };
const levelled = { ...plus, price: 6300, listPrice: 6800, listName: '普通价', priceName: '弦月', ownName: '弦月价', coupons: [{ id: 'a', off: 800, price: 5500 }] };

test('a coupon holds until the end of its last day', () => {
  assert.equal(untilText(at(2027, 1, 26), now), '1 月 25 日到期');
  assert.equal(untilText(at(2026, 12, 28), now), '明天到期');
  assert.equal(untilText(at(2026, 12, 27), now), '今天到期');
  assert.equal(untilText(at(2026, 12, 26, 20, 31), now), '今天 20:30 到期', 'one that came back ends at any time');
  assert.equal(untilText(at(2027, 1, 26, 9), now), '1 月 26 日 08:59 到期');
  assert.equal(untilText(at(2027, 12, 1), now), '2027 年 11 月 30 日到期');
});

test('the best coupon is used unless another one, or none, was chosen', () => {
  assert.deepEqual([costOf(plus), costOf(plus, 'b'), costOf(plus, ''), costOf(plus, 'gone'), costOf({ price: 7 })], [5800, 6300, 6800, 6800, 7]);
  assert.equal(fitOf({ price: 7 }), undefined);
});

test('a card shows what is left to pay, and crosses out what it was', () => {
  assert.match(productCard(plus, {}, []), /<div class="product__special">券后<\/div>[^]*<strong class="num">¥58<\/strong><s class="num"><span class="sr-only">普通价 <\/span>¥68<\/s>/);
  assert.match(productCard(levelled, {}, []), /弦月价，券后[^]*<strong class="num">¥55<\/strong><s class="num"><span class="sr-only">普通价 <\/span>¥68<\/s>/);
  const grouped = { ...plus, special: true, ownName: '老用户价' };
  assert.match(productCard(grouped, {}, []), /老用户价，券后/);
  assert.doesNotMatch(productCard(grouped, {}, []), /普通价/);
  // Nothing to compare with: the price of the level alone, and that is what a coupon lowers.
  const bare = { ...levelled, listPrice: undefined, listName: undefined };
  assert.match(productCard(bare, {}, []), /<span class="sr-only">弦月价 <\/span>¥63</);
  assert.doesNotMatch(productCard({ ...plus, coupons: undefined, ownName: undefined }, {}, []), /券|<s /);
});

test('the parts of a price add up to what is charged', () => {
  for (const [p, want] of [[plus, 5800], [levelled, 5500], [{ ...levelled, listPrice: undefined }, 5500]]) {
    const parts = priceParts(p, p.coupons[0]);
    assert.equal(parts.reduce((sum, [, n]) => sum + n, 0), want);
    assert.equal(parts.at(-1)[0], '优惠券');
  }
  assert.deepEqual(priceParts(levelled, levelled.coupons[0]).map(([name]) => name), ['普通价', '弦月优惠', '优惠券']);
  assert.deepEqual(priceParts(plus), [], 'without a coupon there is only the price');
});

test('the shop shows three coupons, the rest behind one press', () => {
  assert.equal(couponRow(undefined, now), '');
  assert.equal(couponRow([{ ...big, state: 'used', at: at(2026, 12, 3, 9) }], now), '');
  assert.doesNotMatch(couponRow([big], now), /data-coupons/);
  const html = couponRow([big, small, { ...small, id: 'c' }, { ...small, id: 'd' }], now);
  assert.equal(html.match(/class="ticket"/g).length, 3);
  assert.match(html, /data-coupons/);
  assert.match(html, /抱歉 &lt;b&gt;/);
  assert.match(html, /满 ¥50 可用，只限Plus 续费<\/span><span class="is-warn">明天到期/);
  const list = couponList([big, { ...small, state: 'used', at: at(2026, 12, 3, 9) }, { ...small, state: 'expired', expiresAt: at(2026, 12, 18) }, { ...small, state: 'taken' }, { ...small, state: 'unlisted' }], now);
  for (const text of ['不能用的', '12 月 3 日用掉了', '12 月 17 日过期了', '已收回', 'Plus 续费 已下架']) assert.ok(list.includes(text), text);
  assert.doesNotMatch(ticket({ ...small, state: 'used', at: at(2026, 12, 3) }, now), /可用|is-warn/);
});

test('the payment window offers the coupons that fit, and none', () => {
  const html = couponSelect(plus, [big, small], plus.coupons[0], now);
  assert.match(html, /<option value="a" selected>补偿券 · 减 ¥10 · 1 月 25 日到期<\/option><option value="b" >新人券 · 减 ¥5 · 明天到期<\/option><option value="" >这次不用/);
  assert.match(couponSelect(plus, [], undefined, now), /<option value="" selected>这次不用/);
  assert.equal(couponSelect({ ...plus, coupons: undefined }, [big], undefined, now), '');
});

test('one thing is said on the first page, a new coupon before one that ends', () => {
  assert.match(couponNews([small, big], now), /收到一张 ¥10 优惠券<\/strong><span>抱歉 &lt;b&gt;/);
  assert.match(couponNews([small], now), /¥5 新人券明天到期/);
  assert.equal(couponNews([{ ...big, tell: undefined }], now), '');
  assert.equal(couponNews(undefined, now), '');
  assert.equal(untold([big, small, { ...big, state: 'used' }]).length, 2);
});

test('an order says what its coupon took off', () => {
  const o = { id: 'o', name: 'Plus', effect: 'exclusive', status: 'queued', ahead: 1, paidAt: at(2026, 12, 26), cash: 5800, bonus: 0, refundedCash: 0, refundedBonus: 0 };
  assert.match(orderCard({ ...o, couponOff: 1000 }, false, now), /优惠券减 ¥10\.00/);
  assert.doesNotMatch(orderCard(o, false, now), /优惠券/);
});

test('the console writes activities in plain words', () => {
  assert.equal(couponText({ amount: 850, min: 5000, products: [{ name: '甲' }, { name: '乙' }] }), '减 ¥8.50，满 ¥50 可用，只限甲、乙');
  assert.equal(couponText({ amount: 500, min: 0, products: [] }), '减 ¥5');
  assert.equal(wayText({ way: 'lapsed', after: 3 }), '到期 3 天没续自动发');
  assert.equal(presets.signup.days, 35);
  assert.equal(limitText({ users: 0 }), '');
  assert.equal(limitText({ users: 1, user: '小林', product: 'Plus 续费', off: 600 }, true), '小林买「Plus 续费」只能减 ¥6，再减就低于最低成交价');
  assert.match(limitText({ users: 12, user: '小林', product: 'Plus 续费', off: 0 }), /^有 12 位客户减不满。最少的一位买「Plus 续费」减不了/);
});
