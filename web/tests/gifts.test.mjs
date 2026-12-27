import assert from 'node:assert/strict';
import { test } from 'node:test';
import { giftCode, giftFile, giftFileName, giftFrom, giftLink, giftText, giftWhat } from '../gifts.js';
import { api } from '../api.js';
import { createShop, orderCard, productCard } from '../shop.js';

const code = 'K7QM-3XRD-9FWT-HB2V', origin = 'https://accts.example.com';
const plus = { id: 'p', name: 'Plus 独享账号', effect: 'exclusive', plan: 'plus', days: 28, price: 6300, listPrice: 6800, listName: '普通价', priceName: '弦月', stock: 1, allowQueue: true, version: 4, gift: true };

test('a gift code is known by its form, however it is typed', () => {
  for (const text of [code, 'k7qm3xrd9fwthb2v', ' K7QM 3XRD\n9FWT-HB2V ']) assert.equal(giftCode(text), code);
  for (const text of ['', 'ABCDEFGHJK', code + 'A', 'K7QM-3XRD-9FWT-HB2I', 'K7QM-3XRD-9FWT-HB20', '新年快乐']) assert.equal(giftCode(text), '');
});

test('a link carries its code where no server and no preview sees it', () => {
  assert.equal(giftLink(code, origin), `${origin}/gift/#gift=${code}`);
  assert.equal(giftText({ plan: 'plus', days: 28, code }, origin), `送你一个 Plus 独享账号，可用 28 天。打开链接领取：\n${origin}/gift/#gift=${code}`);
  assert.deepEqual(giftFrom('#gift=' + code), { kind: 'gift', code });
  assert.deepEqual(giftFrom('#redeem=k7qm3xrd9fwthb2v'), { kind: 'redeem', code });
  for (const hash of ['', '#', '#invite=ABCDEFGHJK', '#gift=<script>', '#redeem=NEWYEAR']) assert.equal(giftFrom(hash), null);
});

test('the file has one line for each code and a name that every system takes', () => {
  assert.equal(giftFile([code], origin), `﻿礼品码,领取链接\r\n${code},${origin}/gift/#gift=${code}\r\n`);
  assert.equal(giftFileName('论坛/12 月: "a"', +new Date(2026, 11, 26)), '礼品码 论坛 12 月 a 2026-12-26.csv');
  assert.equal(giftFileName('', +new Date(2026, 0, 2)), '礼品码 2026-01-02.csv');
});

test('names are never markup', () => {
  assert.match(giftWhat({ name: '<b>', days: 28, waits: true }), /&lt;b&gt;.*28 天，补货后交付/);
});

test('a card offers a gift only while they are open, and only of accounts', () => {
  assert.match(productCard(plus, { gifts: true }, []), /data-gift="p"[^>]*>送人<[^]*data-buy="p"/);
  assert.doesNotMatch(productCard(plus, {}, []), /送人|product__do/);
  assert.doesNotMatch(productCard({ ...plus, effect: 'manual' }, { gifts: true }, []), /送人/);
  // What somebody can buy for themselves may not be there for others, and the other way round.
  const mine = productCard({ ...plus, allowQueue: false, gift: undefined }, { gifts: true }, []);
  assert.match(mine, /data-gift="p" disabled/);
  assert.match(mine, /data-buy="p" >/);
  const others = productCard({ ...plus, stock: 0, allowQueue: false }, { gifts: true }, []);
  assert.match(others, /data-gift="p" >/);
  assert.match(others, /data-buy="p" disabled/);
  assert.match(productCard(plus, { gifts: true, paused: true }, []), /data-gift="p" disabled/);
});

test('whoever redeemed a code cannot cancel the order that somebody else has paid for', () => {
  const o = { id: 'o', name: 'Plus', effect: 'exclusive', plan: 'plus', status: 'queued', ahead: 0, cash: 0, bonus: 0, refundedCash: 0, refundedBonus: 0, paidAt: '2026-12-26T00:00:00Z' };
  assert.match(orderCard(o, false, 0), /取消并退款/);
  const card = orderCard({ ...o, gift: true }, false, 0);
  assert.doesNotMatch(card, /取消并退款|付款/);
  assert.match(card, /礼品码兑换/);
});

/** A shop without a browser: the views are drawn, dialogs are recorded. */
function stage(answers) {
  globalThis.location = { origin, hash: '' };
  globalThis.CSS = { escape: x => x };
  globalThis.document = { querySelector: () => null, hidden: false };
  const root = { dataset: {}, innerHTML: '', inert: false, listeners: {}, classList: { toggle() {} }, addEventListener(k, f) { this.listeners[k] = f; }, querySelector: () => null, querySelectorAll: () => [], replaceChildren() { this.innerHTML = ''; } };
  const dialogs = [], went = [];
  Object.assign(api, answers);
  const shop = createShop({ root, open: (...a) => dialogs.push(a), modal: { pending: false }, toast() {}, refresh() {}, now: () => 0, go: (...a) => went.push(a) });
  const settle = async () => { for (let i = 0; i < 5; i++) await new Promise(r => setTimeout(r)); };
  return { root, dialogs, went, async show(name) { shop.show(name); await settle(); }, async click(d) { await root.listeners.click({ target: { closest: () => ({ dataset: d }) } }); } };
}
const wallet = { cash: 10000, bonus: 500 };
const base = { products: [plus], wallet, paused: false, canTopup: true, topupMin: 100, topupMax: 200000 };
const reads = shop => ({ shop: async () => shop, orders: async () => ({ orders: [], next: 0 }), wallet: async () => ({ wallet, entries: [], topups: [] }) });

test('the window for a gift says the price of the buyer, whatever coupon there is', async () => {
  const s = stage(reads({ ...base, gifts: true, redeem: true, coupons: [], products: [{ ...plus, ownName: '弦月价', coupons: [{ id: 'c', off: 800, price: 5500 }] }] }));
  await s.show('shop');
  await s.click({ gift: 'p' });
  const [title, body, foot] = s.dialogs.at(-1);
  assert.equal(title, '送人');
  assert.match(body, /普通价[^]*¥68\.00[^]*弦月优惠[^]*-¥5\.00[^]*价格[^]*¥63\.00[^]*¥105\.00[^]*付款后余额[^]*¥42\.00/);
  assert.doesNotMatch(body, /优惠券|¥55/);
  assert.match(foot, /付款 ¥63\.00/);
});

test('bills list codes only for whoever has bought some, and ask for them only then', async () => {
  let asked = 0;
  const gifts = async () => { asked++; return { gifts: [{ id: 'g1', code, tail: 'HB2V', name: 'Plus', plan: 'plus', days: 28, price: 6300, status: 'open', at: '2026-12-26T00:00:00Z' },
    { id: 'g2', tail: 'T4MC', name: 'Plus', plan: 'plus', days: 28, price: 6300, refunded: 3000, status: 'refunded', at: '2026-12-20T00:00:00Z' }] }; };
  const without = stage({ ...reads(base), gifts });
  await without.show('wallet');
  assert.equal(asked, 0);
  assert.doesNotMatch(without.root.innerHTML, /礼品码/);
  const s = stage({ ...reads({ ...base, giftCodes: true }), gifts });
  await s.show('wallet');
  assert.equal(asked, 1);
  assert.match(s.root.innerHTML, /data-bills="gifts">礼品码/);
});

test('bills stay readable when the codes cannot be read', async () => {
  const s = stage({ ...reads({ ...base, giftCodes: true }), gifts: async () => { throw Object.assign(new Error('x'), { status: 500 }); } });
  await s.show('wallet');
  assert.match(s.root.innerHTML, /¥105\.00[^]*data-bills="gifts"/);
});

test('gift cards share the generic title only, never sender text or a product', () => {
  assert.equal(giftText({ code, card: { text: '生日快乐', to: '小满', from: '阿澄' }, plan: 'plus', days: 28 }, origin),
    `你收到一份礼物\n${origin}/gift/#gift=${code}`);
});

test('gift cards accept graphemes, quote markup and only select local art', async () => {
  const { art, cardInside, cardIssue } = await import('../gift-card.js');
  assert.equal(cardIssue({ text: 'Happy New Year My Dear' }), '');
  assert.equal(art('//example.invalid'), '/card-moon.jpg');
  assert.equal(cardIssue({ text: '👩‍💻'.repeat(60), to: '张'.repeat(12) }), '');
  for (const text of ['🎉'.repeat(61), 'https://example.invalid', 'abc.org', 'a\u202e', code]) assert.ok(cardIssue({ text }));
  const html = cardInside({ text: '<img src="x">', from: '<b>', to: '<script>' }, plus);
  assert.match(html, /&lt;img/);
  assert.doesNotMatch(html, /<script>|<b>|src="x"/);
});

test('gift card allows greetings and flags, rejects stacked marks, blank signatures and codes', async () => {
  const { cardIssue } = await import('../gift-card.js');
  for (const text of ['hahahahahahahaha', '6666666666666666', 'Dear Mr.Wang', 'Thanks.See you', 'Best days ever made',
    '🏴\u{e0067}\u{e0062}\u{e0065}\u{e006e}\u{e0067}\u{e007f}', '👨‍👩‍👧‍👧', '你好！']) assert.equal(cardIssue({ text }), '', text);
  for (const text of ['AAAA-BBBB-CCCC-DDDD', '6666-6666-6666-6666', 'K7QM3XRD9FWTHB2V', '看看example.org吧', '例子。中国',
    'a\u{e0067}', 'x' + '\u0e34'.repeat(30), 'x' + '\u0e33'.repeat(30), 'a' + '\u0300'.repeat(5)]) assert.ok(cardIssue({ text }), text);
  for (const from of ['\u200d', '\u2800', '\u3164', '\ufe0f', '\u0300']) assert.ok(cardIssue({ from }), from);
});
