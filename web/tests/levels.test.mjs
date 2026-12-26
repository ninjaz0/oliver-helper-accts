import assert from 'node:assert/strict';
import { test } from 'node:test';
import { discounted, levelLine, levelOf, levelTable, levelUp, losing, moon, newsOf, priceParts, productLabel, reachText, yuanShort } from '../levels.js';
import { productCard } from '../shop.js';

const levels = [{ rank: 1, name: '新月', spent: 10000 }, { rank: 2, name: '弦月', spent: 30000 }, { rank: 3, name: '满月', spent: 80000 }];
const plus = { id: 'p', name: 'Plus 独享账号', effect: 'exclusive', plan: 'plus', days: 28, price: 6300, listPrice: 6800, listName: '普通价', priceName: '弦月', stock: 1, allowQueue: true };
const renew = { id: 'r', name: '续费一次', effect: 'exclusive_renew', plan: 'plus', days: 28, price: 6100 };
const shop = { products: [plus, renew], level: { rank: 2, name: '弦月', next: { name: '满月', need: 43750 }, levels, products: [{ id: 'p', prices: [6500, 6300, 6100] }, { id: 'gone', prices: [1, 1, 1] }], up: { productId: 'r', now: 6100, was: 6350 } } };

test('amounts lose only empty cents', () => {
  assert.deepEqual([yuanShort(43750), yuanShort(80000), yuanShort(5), yuanShort(110)], ['¥437.50', '¥800', '¥0.05', '¥1.10']);
});

test('the line of the shop names the level and what is missing', () => {
  assert.match(levelLine(shop.level), /<strong>弦月<\/strong><span>再消费 <span class="num">¥437\.50<\/span> 升到满月/);
  const first = levelLine({ rank: 0, levels, next: { name: '新月', need: 3200 } });
  assert.doesNotMatch(first, /<strong>|moon__lit/);
  assert.match(first, /再消费 <span class="num">¥32<\/span> 升到新月/);
  assert.doesNotMatch(levelLine({ rank: 3, name: '满月', levels }), /再消费/);
  assert.doesNotMatch(levelLine({ rank: 1, name: '<img>', next: { name: '<b>', need: 1 } }), /<img>|<b>/);
  assert.equal(new Set([0, 1, 2, 3].map(r => moon(r))).size, 4);
});

test('the table marks the own level and leaves out what is not sold any more', () => {
  const html = levelTable(shop);
  assert.equal(html.match(/is-mine/g).length, 3, 'the name, the threshold and one price');
  assert.match(html, /<th scope="row">Plus<\/th><td class="num">¥65<\/td><td class="num is-mine">¥63<\/td><td class="num">¥61<\/td>/);
  assert.doesNotMatch(html, /undefined|¥0\.01/);
  assert.equal(productLabel(renew, shop.products), 'Plus 续费');
  assert.equal(productLabel(plus, [plus, { ...plus, id: 'q' }]), plus.name, 'two of a kind need their names');
  assert.equal(productLabel({ name: '远程协助', effect: 'manual' }, []), '远程协助');
});

test('a new level names one price that fell', () => {
  assert.match(levelUp(shop), /升到弦月了[^]*Plus 续费现在 <span class="num">¥61<\/span>，原来 <span class="num">¥63\.50/);
  assert.equal(levelUp({ ...shop, products: [plus] }), '', 'its product has just been taken out of the shop');
});

test('a card shows the normal price only beside a lower one of the level', () => {
  assert.match(productCard(plus, {}, []), /弦月价[^]*<strong class="num">¥63<\/strong><s class="num"><span class="sr-only">普通价 <\/span>¥68<\/s>/);
  for (const p of [renew, { ...plus, listPrice: undefined, priceName: undefined }, { ...plus, listPrice: undefined, priceName: undefined, special: true }]) assert.doesNotMatch(productCard(p, {}, []), /<s |弦月/);
  assert.deepEqual(priceParts(plus), [['普通价', 6800], ['弦月优惠', -500]]);
  assert.deepEqual(priceParts(renew), []);
  // Somebody with a price of their group is told the difference to that price.
  const grouped = { ...plus, price: 9000, listPrice: 9500, listName: '原价' };
  assert.deepEqual(priceParts(grouped), [['原价', 9500], ['弦月优惠', -500]]);
  assert.match(productCard(grouped, {}, []), /<span class="sr-only">原价 <\/span>¥95</);
  assert.doesNotMatch(productCard(grouped, {}, []), /普通价/);
  // A group that pays more than the normal price has nothing to compare with.
  const alone = { ...plus, listPrice: undefined, listName: undefined };
  assert.deepEqual(priceParts(alone), []);
  assert.match(productCard(alone, {}, []), /弦月价/);
  assert.doesNotMatch(productCard(alone, {}, []), /<s |undefined/);
});

test('the console fills in whole yuan and never more than the normal price or less than the floor', () => {
  assert.deepEqual([97, 94, 90].map(n => discounted(6800, n)), [6500, 6300, 6100]);
  assert.deepEqual([97, 94, 90].map(n => discounted(1000, n)), [970, 940, 900]);
  assert.equal(discounted(6800, 90, 6250), 6250);
  assert.equal(discounted(1, 90), 1);
  assert.equal(discounted(2000, 97), 1900);
});

test('the console knows who would lose a level', () => {
  const users = [{ spent: 35000, atLeast: 0, rank: 2 }, { spent: 0, atLeast: 2, rank: 2 }, { spent: 500, atLeast: 0, rank: 0 }];
  assert.deepEqual(users.map(u => levelOf(levels, u)), [2, 2, 0]);
  assert.equal(losing(levels, users), 0);
  assert.equal(losing([levels[0], { ...levels[1], spent: 40000 }, levels[2]], users), 1);
  assert.equal(losing([levels[0], { ...levels[1], spent: NaN }, levels[2]], users), 1, 'while a number is being typed');
});

test('news of a level goes when the level does', () => {
  const at = (rank, up) => ({ products: [], level: { rank, up } });
  const first = newsOf(null, at(1, {}));
  assert.deepEqual([first.seen, first.shop.level.rank], [false, 1]);
  first.seen = true;
  assert.equal(newsOf(first, at(1)), first, 'it stays while the page is read again');
  assert.equal(newsOf(first, at(2, {})).shop.level.rank, 2);
  assert.equal(newsOf(newsOf(null, at(2, {})), at(1)), null, 'a refund took the level');
  assert.equal(newsOf(first, at(0)), null);
  assert.equal(newsOf(first, { products: [] }), null, 'closed again');
  assert.equal(newsOf(first, undefined), null, 'signed out');
  assert.equal(newsOf(null, at(1)), null);
});

test('the question before opening counts both sides of the change', () => {
  const cheaper = { insiders: 2, all: 5 };
  assert.deepEqual([[0, 1], [0, 2], [1, 2], [2, 1], [1, 0], [2, 0]].map(([from, to]) => reachText(from, to, cheaper)), [
    '2 人的价格会更低。', '5 人的价格会更低。', '3 人的价格会更低，2 人仍按会员价。',
    '3 人恢复原来的价格，2 人仍按会员价。', '2 人恢复原来的价格，已有订单不变。', '5 人恢复原来的价格，已有订单不变。']);
});
