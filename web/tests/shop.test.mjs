import { api, APIError } from '../api.js';
import assert from 'node:assert/strict';
import { test } from 'node:test';
import { availability, browser, byMonth, compare, createShop, describe, inviteFrom, inviteLink, directPay, endingSoon, entriesTable, orderCard, orderStatus, ordersWith, parseYuan, productCard, purchaseNote, renewable, yuan } from '../shop.js';
import { createShopAdmin, orderActions, parseSigned, productPayload } from '../admin/shop.js';
import { createModalController } from '../modal.js';

const now = Date.parse('2026-12-22T00:00:00Z');
const at = days => new Date(now + days * 86400000).toISOString();
const card = { id: 'p1', name: 'Plus 独享', description: '', price: 12800, effect: 'exclusive', plan: 'plus', days: 28, stock: 1, waiting: 0, allowQueue: true, maxPerUser: 0 };
const order = { id: 'o1', name: 'Plus 独享', effect: 'exclusive', plan: 'plus', days: 28, status: 'active', cash: 10000, bonus: 2800, refundedCash: 0, refundedBonus: 0, paidAt: at(-26), startedAt: at(-26), endsAt: at(2) };

test('money is whole cents and never passes through a float', () => {
  for (const [text, cents] of [['0.01', 1], ['1', 100], ['19.9', 1990], ['1.05', 105], ['4.35', 435], [' 2000.00 ', 200000], ['1234567.89', 123456789]]) {
    assert.equal(parseYuan(text), cents, text);
  }
  for (const bad of ['', '-1', '1.005', '1e3', '1,000', 'abc', '.5', '12345678']) assert.ok(Number.isNaN(parseYuan(bad)), bad);
  assert.equal(yuan(105), '¥1.05');
  assert.equal(yuan(-1), '-¥0.01');
  assert.equal(yuan(0), '¥0.00');
  assert.equal(parseSigned('-20.5'), -2050);
  assert.equal(parseSigned(''), 0);
  assert.ok(Number.isNaN(parseSigned('--1')));
});

test('a product says whether it can be had now, later or not at all', () => {
  assert.deepEqual(availability(card), ['有货 · 立即交付', true]);
  assert.deepEqual(availability({ ...card, stock: 0, waiting: 2 }), ['补货后交付', true]);
  assert.deepEqual(availability({ ...card, stock: 0, allowQueue: false }), ['暂时无货', false]);
  const renew = { ...card, effect: 'exclusive_renew' };
  assert.equal(availability(renew, [])[1], false);
  assert.equal(availability(renew, [order])[1], true);
  assert.equal(availability({ ...renew, plan: 'pro' }, [order])[1], false);
  assert.match(productCard(card, {}, []), /data-buy="p1" >购买/);
  // What waits for new stock is bought like the rest. Only the delivery differs.
  const later = productCard({ ...card, stock: 0, waiting: 2 }, {}, []);
  assert.match(later, /补货后交付[^]*btn--primary" data-buy="p1" >购买/);
  assert.doesNotMatch(later, /排队|无货|2 人/);
  assert.match(productCard({ ...card, stock: 0, allowQueue: false }, {}, []), /暂时无货[^]*data-buy="p1" disabled/);
  assert.match(productCard(card, { paused: true }, []), /data-buy="p1" disabled/);
  assert.match(productCard({ ...card, special: true }, {}, []), /老用户价/);
  assert.doesNotMatch(productCard({ ...card, name: '<img src=x>', description: '<b>' }, {}, []), /<img|<b>/);
});

test('orders show their place, what can be cancelled and what can be renewed', () => {
  assert.equal(orderStatus({ ...order, status: 'queued', ahead: 3 })[0], '排队中 · 前面 3 单');
  assert.equal(orderStatus({ ...order, status: 'queued', effect: 'manual' })[0], '等待处理');
  assert.equal(orderStatus({ ...order, status: 'aftersale', reissue: true, ahead: 0 })[0], '等待补发');
  assert.equal(orderStatus({ ...order, status: 'ended' })[0], '已结束');
  assert.equal(orderStatus({ ...order, status: 'ended', effect: 'exclusive_renew', closedAt: at(2) })[0], '已结束');
  assert.equal(orderStatus({ ...order, status: 'ended', effect: 'exclusive_renew', closedAt: at(-9) })[0], '已完成', 'one of the old kind');
  assert.match(orderCard({ ...order, status: 'queued', ahead: 0 }), /data-cancel-order="o1"/);
  assert.doesNotMatch(orderCard(order, true), /data-cancel-order/);
  assert.match(orderCard(order, true), /data-renew="o1"/);
  assert.match(orderCard(order), /data-help="o1"/);
  assert.match(orderCard({ ...order, status: 'aftersale' }), /data-help="o1"/);
  assert.doesNotMatch(orderCard({ ...order, help: '<b>坏了' }), /data-help|<b>/);
  assert.doesNotMatch(orderCard({ ...order, status: 'ended' }), /data-help/);
  assert.deepEqual(renewable([order, { ...order, status: 'ended' }, { ...order, status: 'aftersale' }, { ...order, effect: 'manual' }], 'plus'), [order]);
  // A paid renewal waits for the end, and the order it follows cannot be renewed again.
  const waits = { ...order, id: 'r1', effect: 'exclusive_renew', status: 'queued', pending: true, ahead: 0, startedAt: '', endsAt: '', renewsAt: order.endsAt, parentId: 'o1' };
  assert.equal(orderStatus(waits)[0], '待生效');
  assert.equal(orderStatus({ ...waits, pending: false, ahead: 1 })[0], '排队中 · 前面 1 单');
  assert.match(orderCard(waits), /换新账号.*data-cancel-order="r1"/s);
  assert.doesNotMatch(orderCard({ ...waits, renewsAt: '' }), /换新账号|到期/);
  assert.match(orderCard({ ...order, renewalId: 'r1' }), /已续费/);
  assert.deepEqual(renewable([{ ...order, renewalId: 'r1' }, waits, { ...waits, status: 'active', pending: false }]).map(o => o.id), ['r1']);
  assert.match(orderCard({ ...waits, status: 'active', pending: false }), /data-help/);
  const late = { ...order, id: 'o2', endsAt: at(1) };
  assert.deepEqual(endingSoon([order, late, { ...order, endsAt: at(4) }, { ...order, endsAt: at(-1) }], now).map(o => o.id), ['o2', 'o1']);
});

test('the ledger escapes notes and names other people only to administrators', () => {
  const entry = { id: 1, kind: 'adjust', cash: -500, bonus: 0, cashAfter: 0, bonusAfter: 0, ref: 'adj:1', note: '<script>', at: at(0), tenantId: 'u' };
  const html = entriesTable([entry]);
  assert.match(html, /-¥5\.00/);
  assert.doesNotMatch(html, /<script>|<th>用户/);
  assert.match(entriesTable([entry], id => 'name-' + id), /name-u/);
});

test('sessions are named by browser and system', () => {
  assert.equal(browser('Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15) AppleWebKit/605 Version/18 Safari/605'), 'Safari · macOS');
  assert.equal(browser('Mozilla/5.0 (Windows NT 10.0) AppleWebKit Chrome/140 Safari/537 Edg/140'), 'Edge · Windows');
  assert.equal(browser(''), '其他设备');
});

test('product forms send exact amounts and refuse what the server would', () => {
  const form = { name: ' Plus ', description: '', effect: 'exclusive', price: '19.90', plan: 'plus', rebate: '', max: '0', sort: '1', allowQueue: true, listed: true, keepOldPrice: true };
  assert.deepEqual(productPayload(form), { id: '', version: 0, name: 'Plus', description: '', price: 1990, effect: 'exclusive', plan: 'plus', days: 28, rebateBp: -1, maxPerUser: 0, allowQueue: true, listed: true, sort: 1, keepOldPrice: false });
  assert.equal(productPayload(form, { id: 'p', version: 3, price: 1000 }).keepOldPrice, true);
  assert.equal(productPayload(form, { id: 'p', version: 3, price: 5000 }).keepOldPrice, false, 'only an increase keeps old prices');
  const manual = productPayload({ ...form, effect: 'manual', rebate: '12.5' });
  assert.deepEqual([manual.plan, manual.days, manual.allowQueue, manual.rebateBp], ['', 0, false, 1250]);
  for (const bad of [{ price: '0' }, { price: '1.005' }, { name: ' ' }, { rebate: '51' }, { max: '-1' }]) assert.throws(() => productPayload({ ...form, ...bad }), Error, JSON.stringify(bad));
});

test('only actions that fit the state of an order are offered', () => {
  assert.deepEqual(orderActions({ ...order, status: 'queued' }), ['cancel']);
  assert.deepEqual(orderActions({ ...order, status: 'queued', effect: 'manual' }), ['complete', 'cancel']);
  assert.deepEqual(orderActions(order), ['reissue', 'refund']);
  assert.deepEqual(orderActions({ ...order, help: 'x' }), ['answer', 'reissue', 'refund']);
  assert.deepEqual(orderActions({ ...order, help: 'x', status: 'ended' }), ['answer'], 'an ended order keeps its open request');
  assert.deepEqual(orderActions({ ...order, status: 'aftersale', reissue: true }), ['refund']);
  assert.deepEqual(orderActions({ ...order, effect: 'exclusive_renew' }), ['reissue', 'refund']);
  for (const status of ['ended', 'cancelled', 'refunded']) assert.deepEqual(orderActions({ ...order, status }), []);
});

test('orders in one state are read to the last page', async (t) => {
  const paths = [];
  t.mock.method(globalThis, 'fetch', async (path) => {
    paths.push(String(path));
    return Response.json(paths.length === 1 ? { orders: Array.from({ length: 100 }, (_, i) => ({ ...order, id: 'n' + i, endsAt: at(20) })), next: 7 }
      : { orders: [{ ...order, id: 'old', plan: 'pro' }], next: 0 });
  });
  const all = await ordersWith('active');
  assert.deepEqual(paths, ['/api/shop/orders?status=active&limit=100', '/api/shop/orders?status=active&limit=100&before=7']);
  assert.deepEqual(renewable(all, 'pro').map(o => o.id), ['old']);
  assert.deepEqual(endingSoon(all, now).map(o => o.id), ['old']);
});

test('a direct payment covers what the balance does not', () => {
  const shop = { canTopup: true, topupMin: 100, topupMax: 200000, wallet: { cash: 1000, bonus: 500 } };
  assert.equal(directPay(12800, shop), 11300);
  assert.equal(directPay(1550, shop), 100, 'never below the smallest payment');
  assert.equal(directPay(1500, shop), 0, 'the balance is enough');
  assert.equal(directPay(300000, shop), 0, 'above the largest payment');
  assert.equal(directPay(12800, { ...shop, canTopup: false }), 0);
});

test('a payment says what became of its product', () => {
  const made = (status, purchase) => purchaseNote({ status, purchase: { name: 'Plus', ...purchase } });
  assert.equal(purchaseNote({ status: 'paid' }), '');
  assert.equal(made('pending', { status: 'waiting' }), '用于购买「Plus」');
  assert.equal(made('paid', { status: 'waiting' }), '正在购买「Plus」');
  assert.equal(made('paid', { status: 'placed' }), '已购买「Plus」');
  assert.equal(made('paid', { status: 'failed', reason: '暂时无货' }), '未能购买「Plus」：暂时无货。款项在充值余额中');
  for (const status of ['pending', 'expired', 'refunded']) {
    assert.equal(made(status, { status: 'failed', reason: '已换成新的付款单' }), '「Plus」：已换成新的付款单', 'no money, no failure');
  }
});

test('a renewal is for what ends first, and never for what is renewed already', () => {
  const list = [{ ...order, id: 'late', endsAt: at(20) }, { ...order, id: 'done', endsAt: at(1), renewalId: 'r' }, { ...order, id: 'soon', endsAt: at(2) }];
  assert.deepEqual(renewable(list, 'plus').map(o => o.id), ['soon', 'late']);
  assert.deepEqual(list.map(o => o.id), ['late', 'done', 'soon'], 'the list itself keeps its order');
});

test('an invitation link carries its code where no server sees it', () => {
  const link = inviteLink('H5MJ-Z3', 'https://accts.test');
  assert.equal(link, 'https://accts.test/#invite=H5MJ-Z3');
  assert.equal(inviteFrom(new URL(link).hash), 'H5MJ-Z3');
  assert.equal(new URL(link).search, '');
  for (const bad of ['', '#', '#invite=', '#invite=<b>', '#other=1', '#invite=' + 'a'.repeat(65)]) assert.equal(inviteFrom(bad), '');
});

test('coming back from the payment page asks at most twice, and settles once', async t => {
  let clock = 1e12;
  t.mock.timers.enable({ apis: ['setTimeout'] });
  globalThis.document = { hidden: false };
  t.after(() => { delete globalThis.document; });
  const pending = { no: 't1', amount: 100, status: 'pending', createdAt: at(0), expiresAt: new Date(clock + 9e5).toISOString() };
  const slot = {}, went = [], said = [];
  const root = { dataset: {}, childElementCount: 0, addEventListener() {}, replaceChildren() {}, querySelector: sel => sel === '#topup-status' ? slot : sel === '[data-check-topup]' && /data-check/.test(slot.innerHTML) ? { dataset: { checkTopup: 't1' } } : null };
  t.mock.method(api, 'wallet', async () => ({ wallet: { cash: 0, bonus: 0 }, topups: [pending], entries: [] }));
  t.mock.method(api, 'orders', async () => ({ orders: [], next: 0 }));
  t.mock.method(api, 'shop', async () => ({ products: [], wallet: { cash: 0, bonus: 0 }, canTopup: true, topupMin: 100, topupMax: 1000 }));
  t.mock.method(api, 'topup', async () => pending);
  let answer = pending;
  const ask = t.mock.method(api, 'checkTopup', async () => answer);
  const order = t.mock.method(api, 'placeOrder', async () => assert.fail('only the server places the order'));
  const shop = createShop({ root, toast: text => said.push(text), now: () => clock, go: page => went.push(page), refresh() {}, open() {}, modal: {} });
  const drain = async () => { for (let i = 0; i < 8; i++) await new Promise(setImmediate); };
  shop.back();
  assert.equal(ask.mock.callCount(), 0, 'nothing is being paid');
  shop.show('wallet');
  await drain();
  shop.back(); shop.back(); shop.back();
  await drain();
  assert.equal(ask.mock.callCount(), 1);
  clock += 10500; t.mock.timers.tick(10500); await drain();
  assert.equal(ask.mock.callCount(), 2);
  clock += 60000; t.mock.timers.tick(60000); await drain();
  assert.equal(ask.mock.callCount(), 2, 'it does not go on by itself');
  answer = { ...pending, status: 'paid', purchase: { status: 'placed', name: 'Plus' } };
  shop.back(); await drain();
  shop.back(); await drain();
  assert.equal(ask.mock.callCount(), 3);
  assert.deepEqual(went, ['orders']);
  assert.equal(said.length, 1);
  assert.equal(order.mock.callCount(), 0);
});

const drain = () => new Promise(setImmediate);
async function walletPage(t) {
  let clock = now, click;
  const slot = {}, calls = [], went = [], said = [];
  const root = { dataset: {}, childElementCount: 0, replaceChildren() {},
    addEventListener(name, fn) { if (name === 'click') click = fn; },
    querySelector(sel) {
      if (sel === '#topup-status') return slot;
      const no = sel === '[data-check-topup]' && /data-check-topup="(\w+)"/.exec(slot.innerHTML)?.[1];
      return no ? { dataset: { checkTopup: no } } : null;
    } };
  t.mock.timers.enable({ apis: ['setTimeout'] });
  globalThis.document = { hidden: false };
  t.after(() => { delete globalThis.document; });
  const pending = { no: 'a', amount: 100, status: 'pending', createdAt: at(0), expiresAt: at(1) };
  const paid = { ...pending, status: 'paid', purchase: { status: 'placed', name: 'Plus' } };
  const wallet = { wallet: { cash: 0, bonus: 0 }, topups: [pending], entries: [] };
  const load = t.mock.method(api, 'wallet', async () => wallet);
  t.mock.method(api, 'orders', async () => ({ orders: [], next: 0 }));
  t.mock.method(api, 'shop', async () => ({ products: [], wallet: wallet.wallet }));
  const poll = t.mock.method(api, 'topup', async () => pending);
  const check = t.mock.method(api, 'checkTopup', async no => { calls.push(no); return pending; });
  const shop = createShop({ root, toast: text => said.push(text), now: () => clock, go: page => went.push(page), refresh() {} });
  shop.show('wallet');
  await drain();
  return { shop, slot, calls, went, said, check, load, poll, pending, paid, wallet,
    manual() { return click({ target: { closest: () => ({ dataset: { checkTopup: 'a' }, textContent: '我已付款' }) } }); },
    async advance(ms) { clock += ms; t.mock.timers.tick(ms); await drain(); } };
}

test('the second check cannot follow the user to a different payment', async t => {
  const { shop, calls, pending, wallet, advance } = await walletPage(t);
  shop.back();
  await drain();
  shop.hide();
  wallet.topups = [{ ...pending, no: 'b' }];
  shop.show('wallet');
  await drain();
  await advance(11000);
  assert.deepEqual(calls, ['a']);
  shop.reset();
});

test('the button asks by itself while an automatic check is on its way, and the payment settles once', async t => {
  const { shop, check, poll, manual, pending, paid, advance, said, went } = await walletPage(t);
  const first = Promise.withResolvers(), second = Promise.withResolvers();
  check.mock.mockImplementationOnce(() => first.promise);
  check.mock.mockImplementation(() => second.promise);
  poll.mock.mockImplementation(async () => paid);
  shop.back();
  const pressed = manual();
  assert.equal(check.mock.callCount(), 2);
  first.resolve(pending);
  await drain();
  assert.deepEqual(said, [], 'the older answer says nothing');
  second.resolve(paid);
  await pressed;
  await advance(15000);
  assert.equal(check.mock.callCount(), 2);
  assert.equal(said.length, 1);
  assert.deepEqual(went, ['orders']);
  shop.reset();
});

test('an automatic check that fails is not reported by the button', async t => {
  const { shop, check, manual, paid, said, went } = await walletPage(t);
  const first = Promise.withResolvers();
  check.mock.mockImplementationOnce(() => first.promise);
  shop.back();
  check.mock.mockImplementation(async () => paid);
  const pressed = manual();
  first.reject(Object.assign(new Error('offline'), { status: 0 }));
  await pressed;
  await drain();
  assert.deepEqual(went, ['orders']);
  assert.doesNotMatch(said.join(), /offline/);
  shop.reset();
});

test('an old wallet read cannot restart polling or settle on a later visit to the same number', async t => {
  const { shop, poll, advance, paid, went } = await walletPage(t);
  const gate = Promise.withResolvers();
  poll.mock.mockImplementationOnce(() => gate.promise);
  await advance(3000);
  shop.hide();
  shop.show('wallet');
  await drain();
  gate.resolve(paid);
  await advance(3000);
  assert.deepEqual(went, []);
  assert.equal(poll.mock.callCount(), 2);
  shop.reset();
  await advance(60000);
  assert.equal(poll.mock.callCount(), 2);
});

test('a payment that settled during a refresh is noticed by the next poll', async t => {
  const { shop, wallet, paid, poll, went, advance } = await walletPage(t);
  poll.mock.mockImplementation(async () => paid);
  wallet.topups = [paid];
  shop.show('wallet');
  await drain();
  await advance(3000);
  assert.deepEqual(went, ['orders']);
  shop.reset();
});

test('the payment that was opened last stays on screen, and one with a code is not paid here', async t => {
  const kept = {};
  globalThis.sessionStorage = { getItem: k => kept[k] ?? null, setItem(k, v) { kept[k] = v; }, removeItem(k) { delete kept[k]; } };
  t.after(() => { delete globalThis.sessionStorage; });
  const { shop, slot, wallet, pending, paid, said, went } = await walletPage(t);
  const read = async () => { shop.hide(); shop.show('wallet'); await drain(); };
  wallet.topups = [{ ...pending, no: 'code', byCode: true }, { ...pending, no: 'b' }, pending];
  await read();
  assert.match(slot.innerHTML, /data-check-topup="b"/);
  kept['accts-topup'] = 'a';
  await read();
  assert.match(slot.innerHTML, /data-check-topup="a"/);
  // It arrives while another one is unpaid.
  wallet.topups = [{ ...pending, no: 'b' }, { ...paid, purchase: { status: 'waiting', name: 'Plus' } }];
  await read();
  assert.match(slot.innerHTML, /正在购买「Plus」/);
  assert.doesNotMatch(slot.innerHTML, /付款页/);
  wallet.topups = [{ ...pending, no: 'b' }, paid];
  await read();
  assert.deepEqual([went, said], [['orders'], ['付款成功，已购买「Plus」']]);
  await read();
  assert.equal(said.length, 1, 'told once');
  assert.match(slot.innerHTML, /data-check-topup="b"/);
  kept['accts-topup'] = 'b';
  shop.reset();
  assert.deepEqual(kept, {});
});

test('a payment that is given back while it waits is over', async t => {
  const { shop, slot, poll, wallet, pending, advance, said } = await walletPage(t);
  poll.mock.mockImplementation(async () => ({ ...pending, status: 'paid', purchase: { status: 'waiting', name: 'Plus' } }));
  await advance(3000);
  assert.match(slot.innerHTML, /正在购买「Plus」/);
  const back = { ...pending, status: 'refunded', purchase: { status: 'failed', name: 'Plus', reason: '这笔充值已退款' } };
  poll.mock.mockImplementation(async () => back);
  wallet.topups = [back];
  await advance(3000);
  assert.deepEqual(said, ['充值 ¥1.00 已退款']);
  const asked = poll.mock.callCount();
  await advance(60000);
  assert.equal(poll.mock.callCount(), asked);
  shop.reset();
});

test('what is missing for a product is counted anew, and nothing missing leads back to it', async t => {
  const { shop, wallet, went, load } = await walletPage(t);
  const field = { value: '', focus() {} };
  api.shop.mock.mockImplementation(async () => ({ products: [{ id: 'p', price: 5000 }], wallet: wallet.wallet, canTopup: true, topupMin: 100, topupMax: 200000 }));
  const root = { dataset: {}, childElementCount: 0, addEventListener() {}, replaceChildren() {}, querySelector: sel => sel === '#topup-amount' ? field : null };
  const page = createShop({ root, toast() {}, now: () => now, go: (...to) => went.push(to), refresh() {} });
  shop.hide();
  wallet.topups = [];
  wallet.wallet = { cash: 3000, bonus: 500 };
  page.show('wallet', { id: 'p', parent: 'ord_1', short: 4000, price: 5000 });
  await drain();
  assert.equal(field.value, '15.00');
  wallet.wallet = { cash: 5000, bonus: 0 };
  page.show('wallet', { id: 'p', parent: 'ord_1', short: 4000, price: 5000 });
  await drain();
  assert.deepEqual(went, [['shop', { id: 'p', parent: 'ord_1' }]]);
  assert.ok(load.mock.callCount() > 2);
  page.reset();
  shop.reset();
});

test('the description of a product fills the comparison, and nothing is made up', () => {
  assert.deepEqual(describe('日常写代码\n代码审查：有\n说明见 https://a.test/x\n每人一份'), { rows: [['代码审查', '有']], line: '日常写代码', more: '说明见 https://a.test/x\n每人一份' });
  assert.deepEqual(describe(''), { rows: [], line: '', more: '' });
  const pro = { ...card, id: 'p2', plan: 'pro', stock: 0, waiting: 1, description: '代码审查：<b>' };
  const html = compare([card, pro]);
  assert.match(html, /有效期[^]*28 天[^]*28 天[^]*交付[^]*立即交付[^]*补货后交付/);
  assert.match(html, /代码审查[^]*<td>—<\/td><td>&lt;b&gt;<\/td>/);
  assert.doesNotMatch(html, /5 小时|限额/);
  assert.equal(compare([card]), '');
  assert.equal(compare([{ ...card, description: '日常写代码' }, { ...pro, description: '' }]), '', 'nothing to compare beyond what the cards say');
  assert.doesNotMatch(productCard(card, {}, []), /product__line">[^<]/);
});

test('a month only has a sum when all of it is there', () => {
  const rows = [{ at: at(0), paid: 100, html: 'a' }, { at: at(-40), paid: 50, html: 'b' }];
  assert.match(byMonth(rows, true), /¥1\.00[^]*¥0\.50/);
  assert.doesNotMatch(byMonth(rows, false), /¥0\.50/);
});

/** The product list of the console with its real dialog, on elements that only keep what they are told. */
async function productList(t) {
  const el = () => Object.assign(new EventTarget(), { dataset: {}, style: {}, attrs: {}, children: [], isConnected: true, tabIndex: 0, innerHTML: '', textContent: '',
    classList: { add() {}, remove() {}, toggle() {} }, setAttribute(k, v) { this.attrs[k] = v; }, replaceChildren() { this.innerHTML = ''; }, insertBefore() {},
    querySelector: () => null, querySelectorAll: () => [], matches: () => false, closest: () => null, focus() {} });
  const page = el(), admin = el(), tabs = el(), body = el(), form = el(), error = el(), said = [];
  const dialog = Object.assign(el(), { open: false, showModal() { this.open = true; }, close() { this.open = false; } }), title = el(), text = el(), foot = el(), live = el();
  page.querySelector = sel => ({ '#shop-admin': page.innerHTML && admin, '#shop-tabs': tabs, '#shop-body': body })[sel] || null;
  form.querySelector = sel => sel === '[data-error]' ? error : null;
  const doc = { createElement: el, querySelector: sel => sel === '#shop-edit' && dialog.open ? form : null, activeElement: null };
  for (const x of [dialog, title, text, foot]) x.ownerDocument = doc;
  globalThis.document = doc;
  t.after(() => { delete globalThis.document; });
  const product = { ...card, id: 'prd_1', name: '测试 <b>', price: 100, rebateBp: -1, version: 3 };
  const list = t.mock.method(api, 'shopAdmin', async () => ({ products: [product] }));
  const change = t.mock.method(api, 'shopChange', async () => ({ ok: true }));
  const dialogs = createModalController({ dialog, title, body: text, foot, live });
  const shop = createShopAdmin({ workspace: () => page, snapshot: () => null, dialogs, toast: (...a) => said.push(a),
    openModal: (heading, bodyHTML, footHTML) => dialogs.open({ title: heading, bodyHTML, footHTML }), closeModal: () => dialogs.close() });
  shop.open('products');
  shop.show();
  await drain();
  const click = dataset => admin.onclick({ target: { closest: () => ({ dataset }) } });
  return { page, form, dialogs, body, dialog, title, text, live, list, change, said, product, click, ask: () => click({ deleteProduct: product.id }), confirm: () => form.onsubmit({ preventDefault() {} }) };
}

test('a product is deleted after one question, also if somebody else was quicker', async t => {
  for (const answer of [async () => ({ ok: true }), async () => { throw new APIError('商品已删除', 404, { code: 'product_deleted' }); }]) {
    await t.test(String(answer).includes('throw') ? 'quicker' : 'first', async t => {
      const { body, dialog, text, list, change, said, ask, confirm } = await productList(t);
      assert.match(body.innerHTML, /data-delete-product="prd_1"/);
      ask();
      assert.ok(dialog.open);
      assert.match(text.innerHTML, /删除「测试 &lt;b&gt;」后不能恢复，已有订单不变。/);
      assert.equal(change.mock.callCount(), 0);
      change.mock.mockImplementation(answer);
      list.mock.mockImplementation(async () => ({ products: [] }));
      await confirm();
      await drain();
      assert.deepEqual(change.mock.calls.map(c => c.arguments), [['DELETE', '/products/prd_1', { version: 3 }]]);
      assert.equal(dialog.open, false);
      assert.deepEqual(said, [['商品已删除', 'success']]);
      assert.doesNotMatch(body.innerHTML, /prd_1/);
    });
  }
});

test('a product that was edited meanwhile is not deleted, and the dialog says so', async t => {
  const { body, dialog, live, change, said, ask, confirm } = await productList(t);
  for (const refused of [new APIError('商品已被修改，请刷新后重试', 409, { code: 'product_changed' }), new APIError('不存在', 404, {})]) {
    change.mock.mockImplementation(async () => { throw refused; });
    ask();
    await confirm();
    assert.ok(dialog.open);
    assert.equal(live.textContent, refused.message);
    assert.deepEqual(said, []);
    assert.match(body.innerHTML, /prd_1/);
  }
});

test('a price group names only products that are there', async t => {
  const { body, list, product, click } = await productList(t);
  list.mock.mockImplementation(async path => path === '/groups' ? { groups: [{ id: 'g', name: '老用户', members: 1, prices: { prd_1: 50, prd_gone: 70 } }] } : { products: [product] });
  click({ shopView: 'groups' });
  await drain();
  assert.match(body.innerHTML, /测试 &lt;b&gt; <span class="num">¥0\.50/);
  assert.doesNotMatch(body.innerHTML, /prd_gone|0\.70/);
});

test('the offers share one tab, and a level price is sent with what it was based on', async t => {
  const { page, form, dialogs, body, text, live, title, dialog, list, change, said, click, confirm } = await productList(t);
  const levels = { open: 0, version: 7, levels: [1, 2, 3].map(rank => ({ rank, name: ['新月', '弦月', '满月'][rank - 1], spent: rank * 10000 })),
    products: [{ id: 'prd_1', name: '测试', version: 3, price: 6800, prices: [6500, 0, 6100], floor: 5500 }], users: [{ id: 'u', spent: 20000, atLeast: 0, rank: 2 }], cheaper: { insiders: 2, all: 5 } };
  list.mock.mockImplementation(async path => path === '/levels' ? levels : { groups: [], users: [], products: [] });
  click({ shopView: 'groups' });
  await drain();
  assert.match(body.innerHTML, /data-shop-view="groups">价格组[^]*data-shop-view="levels">会员/);
  const scope = {}, find = page.querySelector;
  page.querySelector = sel => sel === '#level-scope' ? scope : find(sel);
  click({ shopView: 'levels' });
  await drain();
  assert.match(body.innerHTML, /弦月[^]*1 人[^]*¥68\.00[^]*¥65\.00[^]*—[^]*¥61\.00[^]*¥55\.00/);
  assert.match(body.innerHTML, /value="0" selected>不开放/);
  scope.value = '2'; // nothing is open before the question has been answered
  scope.onchange();
  assert.equal(scope.value, 0);
  assert.match(text.innerHTML, /<p>5 人的价格会更低。<\/p>/);
  await confirm();
  await drain();
  assert.deepEqual(change.mock.calls.map(c => c.arguments), [['PUT', '/levels/open', { open: 2, version: 7 }]]);
  change.mock.resetCalls();
  scope.value = '1';
  scope.onchange();
  assert.match(text.innerHTML, /<p>2 人的价格会更低。<\/p>/);
  dialogs.close();
  const typed = { '#lp-1': '66', '#lp-2': '', '#lp-3': '60.5', '#lp-floor': '55' };
  const error = form.querySelector('[data-error]');
  form.querySelector = sel => sel === '[data-error]' ? error : sel in typed ? { value: typed[sel] } : {};
  click({ levelPrices: 'prd_1' });
  assert.match(title.textContent, /会员价 · 测试/);
  for (const [bad, why] of [[{ '#lp-1': '69' }, /新月价不能高于普通价/], [{ '#lp-3': '67' }, /满月价不能高于新月价/], [{ '#lp-3': '54' }, /满月价低于最低成交价/], [{ '#lp-floor': '70' }, /最低成交价不能高于/], [{ '#lp-1': 'x' }, /两位小数/]]) {
    const before = { ...typed };
    Object.assign(typed, bad);
    await confirm();
    assert.match(error.textContent, why);
    Object.assign(typed, before);
  }
  assert.equal(change.mock.callCount(), 0);
  await confirm();
  await drain();
  assert.deepEqual(change.mock.calls.map(c => c.arguments), [['PUT', '/levels/products/prd_1', { version: 3, prices: [6600, 0, 6050], floor: 5500, levels: 7 }]]);
  assert.deepEqual(said.at(-1), ['会员价已保存', 'success']);
  assert.ok(!dialog.open && text && live && !body.inert);
  // What was just saved has a new version. Nothing can be changed before that was read.
  const answers = [];
  list.mock.mockImplementation(() => new Promise((resolve, reject) => answers.push({ resolve, reject })));
  click({ levelPrices: 'prd_1' });
  await confirm();
  assert.equal(body.inert, true);
  click({ shopReload: '' }); // reading once more does not open it either
  assert.equal(body.inert, true);
  answers[0].resolve(levels); // overtaken
  await drain();
  assert.equal(body.inert, true);
  answers[1].resolve({ ...levels, version: 8 });
  await drain();
  assert.equal(body.inert, false);
  click({ levelPrices: 'prd_1' });
  await confirm();
  assert.equal(change.mock.calls.at(-1).arguments[2].levels, 8);
  answers[2].reject(new APIError('网络已断开', 0));
  await drain();
  assert.equal(body.inert, false);
  assert.match(body.innerHTML, /网络已断开[^]*重试/, 'the old list cannot be used');
  assert.doesNotMatch(body.innerHTML, /data-level-prices/);
});
