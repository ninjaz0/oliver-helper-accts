// The shop page against a made-up core: what is shown, what is sent, and that
// nothing is sent twice or paid by an earlier payment.
import assert from 'node:assert/strict';
import { test } from 'node:test';
import { readFileSync } from 'node:fs';

const file = (path) => readFileSync(new URL(path, import.meta.url), 'utf8');
const module = (code) => 'data:text/javascript;base64,' + Buffer.from(code).toString('base64');
const flush = async () => { for (let i = 0; i < 8; i++) await new Promise((r) => setImmediate(r)); };

class Element {
  dataset = {}; attrs = {}; children = []; listeners = {}; names = new Set(); value = ''; disabled = false; isConnected = true; offsetWidth = 80;
  style = { setProperty() {} };
  classList = { add: (k) => this.names.add(k), remove: (k) => this.names.delete(k), contains: (k) => this.names.has(k), toggle: (k, on) => (on ? this.names.add(k) : this.names.delete(k)) };
  constructor(tag) { this.tagName = tag.toUpperCase(); }
  set className(v) { this.names = new Set(v.split(' ')); }
  get className() { return [...this.names].join(' '); }
  get textContent() { return this.children.map((c) => c.textContent ?? c.text ?? c).join(''); }
  set textContent(t) { this.children = t ? [{ text: t }] : []; }
  setAttribute(k, v) { this.attrs[k] = v; }
  addEventListener(k, fn) { (this.listeners[k] ||= []).push(fn); }
  removeEventListener(k, fn) { this.listeners[k] = (this.listeners[k] || []).filter((f) => f !== fn); }
  append(...els) { this.children.push(...els); }
  replaceChildren(...els) {
    const had = this.all().includes(document.activeElement);
    this.children = els;
    if (had && !this.all().includes(document.activeElement)) document.activeElement = body;
  }
  remove() {}
  focus() { if (!this.disabled) document.activeElement = this; }
  contains(el) { return this.all().includes(el); }
  all() { return [this, ...this.children.flatMap((c) => (c instanceof Element ? c.all() : []))]; }
  querySelectorAll(q) { return this.all().filter((n) => q.split(',').some((s) => s.trim().startsWith('[data-fkey=') ? n.dataset.fkey === s.trim().slice(12, -2) : s.trim().startsWith('.') ? s.trim().slice(1).split('.').every((c) => n.names.has(c)) : n.tagName === s.trim().toUpperCase())); }
  querySelector(q) { return this.querySelectorAll(q)[0]; }
}
globalThis.Node = Element;
globalThis.CSS = { escape: (s) => s };
const body = new Element('body');
globalThis.document = { documentElement: new Element('html'), body, activeElement: body, addEventListener() {}, createElement: (t) => new Element(t),
  createElementNS: (_, t) => new Element(t), createTextNode: (text) => ({ text }), querySelector: () => null };
let respond, calls = [];
const win = globalThis.window = Object.assign(new Element('window'), { attachErrorLog() {}, Events: { On() {} }, Clipboard: {},
  Call: { ByName: async (_, method, params) => { calls.push([method, params]); return respond(method, params); } } });
const ui = module(file('../frontend/ui.js').replace("import { Call, Clipboard, Events } from '/wails/runtime.js';", 'const {Call, Clipboard, Events} = window;')
  .replace("'./motion.js'", JSON.stringify(new URL('../../../web/motion.js', import.meta.url).href)).replace("export { NoticeQueue } from './notices.js';", ''));
const cards = module(file('../frontend/exclusive.js').replace("'./ui.js'", JSON.stringify(ui)));
const { createShop, orderLines, outcome, parseYuan, productLine, yuan } = await import(module(file('../frontend/shop.js')
  .replace("'./ui.js'", JSON.stringify(ui)).replace("'./exclusive.js'", JSON.stringify(cards))
  .replace("'./qr.js'", JSON.stringify(new URL('../../../web/qr.js', import.meta.url).href))));

const NOW = Date.parse('2026-12-23T10:00:00Z'), at = (hours) => new Date(NOW + hours * 3600000).toISOString();
const plus = (more) => ({ id: 'p1', name: 'Plus 独享账号', effect: 'exclusive', plan: 'plus', days: 28, price: 8800, stock: 1, allowQueue: true, waiting: 0, maxPerUser: 0, version: 3, ...more });
const renewal = { id: 'p2', name: 'Plus 续费', effect: 'exclusive_renew', plan: 'plus', days: 28, price: 8000, version: 1 };
const order = (more) => ({ id: 'ord_1', name: 'Plus 独享账号', effect: 'exclusive', plan: 'plus', days: 28, status: 'active', productId: 'p1', cardEmail: 'a@example.test', endsAt: at(48), ...more });
const shopOf = (more) => ({ products: [plus(), renewal], orders: [], payments: [], balance: 0, lastOrder: 'ord_0', canTopup: true, topupMin: 100, topupMax: 200000, confirmed: true, ...more });
const payment = (no, more) => ({ no, amount: 8800, status: 'pending', expiresAt: at(0.5), ...more });
const paid = (no, more) => payment(no, { status: 'paid', ...more });

function open(t, answer, apis = ['setTimeout']) {
  calls = [];
  body.children = [];
  t.mock.timers.enable({ apis });
  respond = answer;
  const root = new Element('main'), actions = new Element('div'), notices = { said: [], info(text, { onShown } = {}) { this.said.push(text); onShown?.(); }, error(text, { until } = {}) { this.said.push('!' + text); this.until = until; } };
  const used = [], state = { shown: true };
  const shop = createShop({ root, actions, notices, now: () => state.now ?? NOW, shown: () => state.shown, useCard: (e) => used.push(e) });
  const dialog = () => body.children.filter((c) => c instanceof Element && c.names.has('scrim') && !c.inert).at(-1)?.children[0];
  const press = async (label, where = dialog() || root, wait = 500) => {
    const b = [...where.all(), ...(where === root ? actions.all() : [])].find((n) => n.tagName === 'BUTTON' && n.textContent === label && !n.disabled);
    assert.ok(b, 'no button ' + label + ' in ' + where.textContent);
    for (const fn of b.listeners.click) fn({ timeStamp: performance.now() + wait }); // nobody is faster on purpose
    await flush();
  };
  const tick = async (ms) => { t.mock.timers.tick(ms); await flush(); };
  t.after(() => shop.reset());
  return { shop, root, actions, notices, dialog, press, tick, used, state, input: () => dialog()?.querySelector('input'), sent: (m) => calls.filter(([x]) => x === m).map(([, p]) => p) };
}

test('amounts stay whole cents', () => {
  assert.deepEqual(['100', '0.5', '12.34', ' 7 ', '1.', '1.234', '-1', '1e3', ''].map(parseYuan), [10000, 50, 1234, 700, NaN, NaN, NaN, NaN, NaN]);
  assert.deepEqual([0, 5, 8800, -1200].map(yuan), ['¥0.00', '¥0.05', '¥88.00', '-¥12.00']);
});

test('nothing speaks of a queue before the payment', () => {
  assert.deepEqual([plus(), plus({ stock: 0, waiting: 2 }), plus({ stock: 0, allowQueue: false }), plus({ maxPerUser: 1 }), { effect: 'manual' }].map(productLine), [
    { text: '28 天 · 有货', can: true }, { text: '28 天 · 补货后交付', can: true }, { text: '28 天 · 暂时无货', can: false },
    { text: '28 天 · 有货 · 每人限购 1 件', can: true }, { text: '人工服务', can: true }]);
  assert.equal(outcome(order({ status: 'queued', ahead: 2 })).text, '前面 2 单');
  assert.deepEqual(outcome(order({ status: 'queued', effect: 'exclusive_renew' })), { title: '续费成功', text: '' }, 'a renewal waits for its day, not in a queue');
});

test('orders tell what comes next, the most urgent first', () => {
  const s = shopOf({ orders: [
    order({ id: 'ord_q', status: 'queued', cardEmail: '', endsAt: undefined, ahead: 0 }), order({ id: 'ord_far', endsAt: at(400), cardEmail: 'far@example.test' }), order(),
    order({ id: 'ord_done', endsAt: at(30), renewalId: 'ord_next', cardEmail: 'done@example.test' }),
    order({ id: 'ord_next', effect: 'exclusive_renew', status: 'queued', pending: true, parentId: 'ord_done', renewsAt: at(30), endsAt: undefined }),
    order({ id: 'ord_bad', status: 'aftersale', endsAt: undefined }), order({ id: 'ord_man', effect: 'manual', status: 'queued', cardEmail: '', name: '人工', endsAt: undefined })] });
  const lines = orderLines(s, NOW);
  assert.deepEqual(lines.map((l) => [l.order.id, !!l.renew, l.soon]), [['ord_done', false, false], ['ord_1', true, true], ['ord_far', true, false], ['ord_q', false, false], ['ord_bad', false, false], ['ord_man', false, false]]);
  assert.match(lines[0].text, /换新账号$/);
  assert.deepEqual(lines.slice(3).map((l) => l.text), ['排队中 · 下一个', '售后中', '等待处理']);
  assert.equal(orderLines(shopOf({ orders: [order({ endsAt: at(-1) })] }), NOW)[0].renew, undefined);
  assert.equal(orderLines(shopOf({ orders: [order({ status: 'aftersale', excluded: true })] }), NOW)[0].text, '被封，不在质保内');
});

test('a purchase is sent once, with the password when it is needed and with what the user saw', async (t) => {
  let release;
  const p = open(t, (m) => m === 'shop_get' ? shopOf({ balance: 10000, confirmed: false }) : m === 'shop_buy' ? new Promise((r) => { release = r; }) : {});
  p.shop.open();
  await flush();
  await p.press('购买');
  assert.match(p.dialog().textContent, /付款后余额¥12.00/);
  await p.press('付款 ¥88.00');
  assert.equal(p.sent('shop_buy').length, 0, 'not without a password');
  p.input().value = 'secret';
  await p.press('付款 ¥88.00');
  assert.equal(p.input().value, '', 'the password leaves the page at once');
  await assert.rejects(p.press('请稍候…'), /no button/);
  p.dialog().onkeydown({ key: 'Enter', timeStamp: performance.now() + 500, target: { tagName: 'INPUT' }, preventDefault() {} });
  await flush();
  assert.deepEqual(p.sent('shop_buy'), [{ buy: { productId: 'p1', parentId: '', price: 8800, seen: { after: 'ord_0', version: 3 } }, password: 'secret' }]);
  const bought = order({ cardEmail: 'new@example.test' });
  respond = (m) => m === 'shop_get' ? shopOf({ balance: 1200, orders: [bought] }) : {};
  release({ order: { id: 'ord_1', name: 'x', status: 'active' }, confirmed: true });
  await flush();
  assert.match(p.dialog().textContent, /购买成功new@example.test/);
  await p.press('一键上号');
  assert.deepEqual(p.used, ['new@example.test']);
});

test('the second click of a double click does not pay', async (t) => {
  for (const balance of [0, 10000]) {
    const p = open(t, (m) => m === 'shop_get' ? shopOf({ balance }) : m === 'shop_buy' ? { error: { code: 'price_changed', text: '商品价格已更新' } } : {});
    p.shop.open();
    await flush();
    await p.press('购买');
    const pay = p.dialog().all().find((n) => n.names.has('btn--primary')), at = performance.now();
    const click = async (timeStamp) => { for (const fn of pay.listeners.click) fn({ timeStamp }); await flush(); };
    // What counts is when the finger went down, however late the page hears of it.
    for (const ms of [-50, 0, 300]) await click(at + ms);
    assert.equal(p.sent('shop_buy').length, 0);
    assert.ok(p.dialog(), 'the window stays');
    await click(performance.now() + 500);
    assert.equal(p.sent('shop_buy').length, 1);
    p.shop.reset();
    t.mock.timers.reset();
  }
});

test('only a wrong password keeps the window, anything else leads back to the shop', async (t) => {
  let answer = { error: { code: 'wrong_password', text: '密码不正确' }, confirmed: false };
  let page = shopOf({ balance: 10000, confirmed: false });
  const p = open(t, (m) => { if (m === 'shop_get') return page; if (m !== 'shop_buy') return {}; if (answer instanceof Error) throw answer; return answer; });
  p.shop.open();
  await flush();
  await p.press('购买');
  p.input().value = 'wrong';
  await p.press('付款 ¥88.00');
  assert.match(p.dialog().textContent, /密码不正确/);
  await p.press('取消');
  page = shopOf({ balance: 10000 });
  for (const code of ['price_changed', 'amount_changed', 'already_bought', 'product_changed', 'payment_unclear', 'purchase_waiting', 'sold_out', 'shop_paused', 'too_many_attempts', undefined]) {
    answer = { error: { code, text: 'because' }, confirmed: true };
    p.notices.said.length = 0;
    await p.press('购买');
    const reads = p.sent('shop_get').length;
    await p.press('付款 ¥88.00');
    assert.equal(p.dialog(), undefined, code);
    assert.deepEqual([p.notices.said, p.sent('shop_get').length], [['!because'], reads + 1], code);
  }
  // The confirmation ran out: the next window asks for the password.
  answer = { error: { code: 'confirm_required', text: '请输入登录密码' }, confirmed: false };
  await p.press('购买');
  page = shopOf({ balance: 10000, confirmed: false });
  p.notices.said.length = 0;
  await p.press('付款 ¥88.00');
  assert.deepEqual([p.dialog(), p.notices.said], [undefined, ['!密码确认已过期，请重新选择']]);
  await p.press('购买');
  assert.match(p.dialog().textContent, /确认购买.*登录密码/);
});

test('the next try makes an old refusal go', async (t) => {
  const p = open(t, (m) => m === 'shop_get' ? shopOf({ balance: 10000 }) : m === 'shop_buy' ? { error: { code: 'price_changed', text: '商品价格已更新' } } : {});
  p.shop.open();
  await flush();
  await p.press('购买');
  await p.press('付款 ¥88.00');
  const { until } = p.notices;
  assert.equal(until(), false);
  let gone;
  p.notices.onChange = () => { gone ??= until(); };
  await p.press('购买');
  assert.equal(gone, true);
});

test('what is missing is topped up first, and then the user buys', async (t) => {
  let pay = payment('8611', { amount: 7600 }), balance = 1200;
  const p = open(t, (m, q) => m === 'shop_get' ? shopOf({ balance }) : m === 'shop_payment' || m === 'shop_buy' && q.amount ? { payment: pay, confirmed: true } : m === 'shop_buy' ? { order: order() } : {});
  p.shop.open();
  await flush();
  await p.press('购买');
  assert.match(p.dialog().textContent, /^充值/);
  assert.equal(p.input().value, '76.00');
  await p.press('支付宝支付');
  assert.deepEqual([p.sent('shop_buy'), p.sent('shop_pay_in_browser')], [[{ amount: 7600, password: '' }], [{ no: '8611' }]]);
  assert.match(p.dialog().textContent, /在浏览器里付款¥76.00关闭打开付款页/);
  // Somebody else's answer, or none at all, changes nothing.
  pay = payment('8622');
  await p.tick(3000);
  assert.match(p.dialog().textContent, /网络已断开/);
  pay = paid('8611', { amount: 7600 });
  balance = 8800;
  await p.tick(3000);
  assert.match(p.dialog().textContent, /充值成功余额 ¥88.00/);
  assert.deepEqual(p.sent('shop_seen'), [{ no: '8611' }]);
  const asked = calls.length;
  await p.tick(60000);
  assert.equal(calls.length, asked, 'it goes on asking');
  assert.equal(p.sent('shop_buy').length, 1, 'nothing is bought by itself');
  await p.press('继续购买');
  assert.match(p.dialog().textContent, /确认购买Plus 独享账号Plus · 28 天/);
  assert.equal(p.sent('shop_buy').length, 1);
  await p.press('付款 ¥88.00');
  assert.deepEqual(p.sent('shop_buy')[1].buy, { productId: 'p1', parentId: '', price: 8800, seen: { after: 'ord_0', version: 3 } });
  assert.deepEqual(p.notices.said, [], 'told twice');
});

test('what the window suggests can be topped up', async (t) => {
  for (const [now, value, said] of [[{ balance: 8750 }, '1.00'], [{ topupMax: 5000 }, '50.00'], [{ canTopup: false }, '', '!余额不足，还差 ¥88.00，请联系管理员']]) {
    const p = open(t, (m) => m === 'shop_get' ? shopOf(now) : {});
    p.shop.open();
    await flush();
    await p.press('购买');
    if (said) assert.deepEqual([p.dialog(), p.notices.said], [undefined, [said]]);
    else assert.equal(p.input().value, value);
    p.shop.reset();
    t.mock.timers.reset();
  }
  const p = open(t, (m) => m === 'shop_get' ? shopOf() : {});
  p.shop.open();
  await flush();
  await p.press('充值');
  assert.equal(p.input().value, '');
});

test('only the payment that was agreed to is opened', async (t) => {
  for (const other of [{ amount: 7600 }, { status: 'expired' }]) {
    const p = open(t, (m) => m === 'shop_get' ? shopOf() : m === 'shop_buy' ? { payment: payment('8622', other), confirmed: true } : {});
    p.shop.open();
    await flush();
    await p.press('购买');
    await p.press('支付宝支付');
    assert.equal(p.dialog(), undefined, JSON.stringify(other));
    assert.deepEqual([p.sent('shop_pay_in_browser'), p.notices.said], [[], ['!付款有变动，请重新选择']]);
    p.shop.reset();
    t.mock.timers.reset();
  }
});

/** A shop that offers codes, with a clock that goes on with the timers. */
function scan(t, more) {
  const w = { balance: 0, buy: () => ({ payment: w.pay }), ask: () => ({ payment: { ...w.pay, code: undefined, codeSeconds: undefined } }), ...more };
  w.make = (no, more) => (w.pay = payment(no, { byCode: true, code: 'https://qr.alipay.com/' + no, codeSeconds: 180, ...more }));
  w.make('8611');
  const p = open(t, (m, q) => m === 'shop_get' ? shopOf({ codes: true, balance: w.balance }) : m === 'shop_buy' ? w.buy(q) : m === 'shop_payment' ? w.ask(q) : {}, ['setTimeout', 'Date']);
  p.w = w;
  p.code = () => p.dialog()?.all().some((n) => n.attrs['aria-label'] === '付款二维码');
  p.start = async () => {
    p.shop.open();
    await flush();
    await p.press('购买');
    await p.press('生成付款码');
  };
  p.sleep = async (ms) => { t.mock.timers.setTime(Date.now() + ms); await p.tick(3000); };
  return p;
}

test('a code is there for three minutes, and its money after that too', async (t) => {
  let answer;
  const p = scan(t, { buy: () => new Promise((r) => { answer = r; }) });
  await p.start();
  assert.match(p.dialog().textContent, /^正在生成付款码¥88.00/);
  answer({ payment: p.w.pay });
  await flush();
  assert.deepEqual(p.sent('shop_buy'), [{ amount: 8800, way: 'code', password: '' }]);
  assert.match(p.dialog().textContent, /^用支付宝扫码¥88.00剩余 3:00关闭$/);
  assert.ok(p.code());
  await p.tick(61000);
  assert.match(p.dialog().textContent, /剩余 1:59/);
  await p.tick(118000);
  assert.match(p.dialog().textContent, /剩余 0:01/);
  await p.tick(1100);
  assert.match(p.dialog().textContent, /^重新生成付款码¥88.00重新生成.关闭$/);
  assert.ok(!p.code());
  p.w.pay = { ...p.w.pay, status: 'paid' };
  p.w.balance = 8800;
  await p.tick(3000);
  assert.match(p.dialog().textContent, /^充值成功余额 ¥88.00完成继续购买$/);
  assert.deepEqual(p.sent('shop_pay_in_browser'), []);
});

test('a computer that slept shows no old code', async (t) => {
  for (const answer of [undefined, () => ({ error: { text: 'offline' } })]) {
    const p = scan(t, answer && { ask: answer });
    await p.start();
    await p.sleep(200000);
    assert.match(p.dialog().textContent, /^重新生成付款码/);
    assert.ok(!p.code());
    p.shop.reset();
    t.mock.timers.reset();
  }
});

test('the time of the server does not make the countdown jump', async (t) => {
  const p = scan(t);
  await p.start();
  p.state.now = NOW + 600000;
  await p.tick(3000);
  assert.match(p.dialog().textContent, /剩余 2:57/);
});

test('another code is asked for in the place of the old one', async (t) => {
  const p = scan(t);
  await p.start();
  await p.tick(181000);
  // Nobody knows whether the old one was paid: it stays, and there is no other.
  p.w.buy = () => ({ error: { code: 'payment_unclear', text: '上一笔付款暂时无法核对，请稍后再试' } });
  await p.press('重新生成');
  assert.deepEqual(p.sent('shop_buy')[1], { amount: 8800, way: 'code', instead: '8611', password: '' });
  assert.match(p.dialog().textContent, /^重新生成付款码¥88.00重新生成.上一笔付款暂时无法核对，请稍后再试关闭$/);
  assert.ok(!p.code());
  await p.tick(3000);
  assert.equal(p.sent('shop_payment').at(-1).no, '8611');
  p.w.buy = () => ({ payment: p.w.make('8622') });
  await p.press('重新生成');
  assert.match(p.dialog().textContent, /用支付宝扫码¥88.00剩余 3:00/);
  await p.tick(181000);
  // This one was paid after all.
  p.w.buy = () => ({ payment: paid('8622', { byCode: true }) });
  p.w.balance = 8800;
  await p.press('重新生成');
  assert.equal(p.sent('shop_buy')[3].instead, '8622');
  assert.match(p.dialog().textContent, /^充值成功余额 ¥88.00/);
  assert.deepEqual(p.sent('shop_seen'), [{ no: '8622' }]);
});

test('a reason stays until the next click, and only a lost network goes by itself', async (t) => {
  const p = scan(t);
  await p.start();
  await p.tick(181000);
  p.w.buy = () => ({ error: { code: 'payment_unclear', text: '上一笔付款暂时无法核对，请稍后再试' } });
  await p.press('重新生成');
  const asked = p.sent('shop_payment').length;
  for (let i = 0; i < 3; i++) await p.tick(3000);
  assert.match(p.dialog().textContent, /上一笔付款暂时无法核对/);
  assert.equal(p.sent('shop_payment').length, asked + 3);
  let answer;
  p.w.buy = () => new Promise((r) => { answer = r; });
  await p.press('重新生成');
  assert.doesNotMatch(p.dialog().textContent, /无法核对/);
  answer({ payment: p.w.make('8622') });
  await flush();
  assert.match(p.dialog().textContent, /^用支付宝扫码¥88.00剩余 3:00关闭$/);
  // Of the network: gone with the first answer, and that asks the provider.
  const ask = p.w.ask;
  p.w.ask = () => { throw new Error('offline'); };
  await p.tick(3000);
  assert.match(p.dialog().textContent, /网络已断开/);
  p.w.ask = ask;
  await p.tick(3000);
  assert.equal(p.sent('shop_payment').at(-1).check, true);
  assert.doesNotMatch(p.dialog().textContent, /网络已断开/);
});

test('nobody hears that nothing was paid while an earlier code may have been', async (t) => {
  let shop = () => shopOf({ codes: true });
  const w = { balance: 0 };
  const p = scan(t, w), answer = respond;
  respond = (m, q) => m === 'shop_get' ? shop() : answer(m, q);
  await p.start();
  await p.tick(181000);
  // Offline: the request for another code never gets through.
  p.w.buy = () => ({ checking: true, topupOnly: true });
  p.w.ask = () => { throw new Error('offline'); };
  shop = () => ({ checking: true, topupOnly: true, error: { text: 'offline' } });
  await p.press('重新生成');
  assert.match(p.dialog().textContent, /^重新生成付款码¥88.00重新生成.网络已断开，恢复后自动核对关闭$/);
  await p.tick(5000);
  await p.press('重新生成');
  assert.equal(p.sent('shop_buy').length, 3);
  assert.match(p.dialog().textContent, /网络已断开/);
  // Back again. The new request is ended, and the old code turns out to be paid.
  shop = () => { const r = shopOf({ codes: true, ended: true, topupOnly: true, others: true, again: true }); shop = () => shopOf({ codes: true, balance: 8800 }); return r; };
  p.w.ask = () => ({ payment: paid('8611', { byCode: true }) });
  await p.tick(5000);
  assert.match(p.dialog().textContent, /^充值成功/);
  assert.deepEqual(p.notices.said, []);
});

test('a lost top-up is told, and of money only if nothing else may have been paid', async (t) => {
  for (const [more, said] of [[{}, ['上次充值没有完成，没有扣款']], [{ others: true }, ['上次充值没有完成']], [{ others: true, again: true }, []]]) {
    const p = open(t, (m) => m === 'shop_get' ? shopOf({ ended: true, topupOnly: true, ...more }) : {});
    p.shop.open();
    await flush();
    assert.deepEqual(p.notices.said, said);
    p.shop.reset();
    t.mock.timers.reset();
  }
});

test('what a question was answered goes with the next answer', async (t) => {
  const p = scan(t), ask = p.w.ask;
  await p.start();
  p.w.ask = () => ({ error: { code: 'busy', text: '请求过于频繁' } });
  await p.tick(3000);
  assert.match(p.dialog().textContent, /请求过于频繁/);
  p.w.ask = ask;
  await p.tick(3000);
  assert.match(p.dialog().textContent, /剩余 2:54关闭$/);
});

test('money that is found on the way to another code is told once', async (t) => {
  let shop = { checking: true, topupOnly: true, error: { text: 'offline' } };
  const p = scan(t), answer = respond;
  await p.start();
  await p.tick(181000);
  respond = (m, q) => m === 'shop_get' ? shop : answer(m, q);
  p.w.buy = () => ({ checking: true, topupOnly: true });
  p.w.ask = () => { throw new Error('offline'); };
  await p.press('重新生成');
  // Back, and the user is quicker than the next question.
  shop = shopOf({ codes: true, balance: 8800, ended: true, topupOnly: true, others: true, again: true, results: [paid('8611', { byCode: true })] });
  p.w.buy = () => ({ payment: paid('8611', { byCode: true }) });
  await p.press('重新生成');
  assert.match(p.dialog().textContent, /^充值成功/);
  assert.deepEqual(p.notices.said, []);
  assert.deepEqual(p.sent('shop_seen')[0], { no: '8611' });
});

test('a button that waited has the focus again when its window closes', async (t) => {
  let answer;
  const p = scan(t), before = respond;
  p.shop.open();
  await flush();
  const button = () => p.actions.all().find((n) => n.dataset.fkey === 'shop:topup');
  button().focus();
  respond = (m, q) => m === 'shop_get' ? new Promise((r) => { answer = r; }) : before(m, q);
  await p.press('充值');
  await p.tick(300);
  assert.equal(document.activeElement, body);
  let back;
  const focus = Element.prototype.focus;
  Element.prototype.focus = function () { if (this === button()) back = this; focus.call(this); };
  t.after(() => { Element.prototype.focus = focus; });
  answer(shopOf({ codes: true }));
  await flush();
  assert.equal(back, button());
  assert.equal(document.activeElement, p.input());
});

test('what was paid for is offered although the shop could not be read when the money came', async (t) => {
  const p = scan(t), answer = respond;
  await p.start();
  respond = (m, q) => m === 'shop_get' ? { error: { text: 'offline' } } : answer(m, q);
  p.w.pay = { ...p.w.pay, status: 'paid' };
  await p.tick(3000);
  assert.match(p.dialog().textContent, /充值成功¥88.00/);
  respond = answer;
  p.w.balance = 8800;
  await p.press('继续购买');
  assert.match(p.dialog().textContent, /^确认购买Plus 独享账号Plus · 28 天/);
});

test('a second press of the key that sent the form closes nothing', async (t) => {
  let answer;
  const p = scan(t, { buy: () => new Promise((r) => { answer = r; }) });
  await p.start();
  await p.press('关闭', undefined, 0);
  assert.match(p.dialog().textContent, /^正在生成付款码/);
  answer({ payment: p.w.pay });
  await flush();
  await p.press('关闭', undefined, 0);
  assert.ok(p.code());
  await p.press('关闭');
  assert.equal(p.dialog(), undefined);
});

test('a button says that it waits when the shop is slow to answer', async (t) => {
  let answer;
  const p = scan(t), before = respond;
  p.shop.open();
  await flush();
  respond = (m, q) => m === 'shop_get' ? new Promise((r) => { answer = r; }) : before(m, q);
  await p.press('充值');
  const text = () => p.actions.textContent + p.root.textContent;
  assert.doesNotMatch(text(), /请稍候/);
  await p.tick(300);
  assert.match(p.actions.textContent, /请稍候…/);
  answer(shopOf({ codes: true }));
  await flush();
  assert.match(p.dialog().textContent, /^充值/);
  assert.doesNotMatch(text(), /请稍候/);
});

test('a clock that is put back leaves the code no longer than its time', async (t) => {
  const p = scan(t);
  await p.start();
  const clock = Date.now;
  Date.now = () => clock() - 3600000;
  t.after(() => { Date.now = clock; });
  await p.tick(250);
  assert.match(p.dialog().textContent, /剩余 [23]:\d\d/);
  // Whatever the clock says: once nobody asks any more, there is no code.
  p.state.now = NOW + 32 * 60000;
  await p.tick(3000);
  assert.ok(!p.code());
  assert.match(p.dialog().textContent, /^重新生成付款码/);
});

test('the first try is unclear before there is a code', async (t) => {
  const p = scan(t, { buy: () => ({ error: { code: 'payment_unclear', text: '上一笔付款暂时无法核对，请稍后再试' } }) });
  await p.start();
  assert.equal(p.dialog(), undefined);
  assert.deepEqual(p.notices.said, ['!上一笔付款暂时无法核对，请稍后再试']);
});

test('without a code the browser opens', async (t) => {
  const p = scan(t);
  p.w.pay = payment('8611');
  await p.start();
  assert.deepEqual(p.sent('shop_pay_in_browser'), [{ no: '8611' }]);
  assert.match(p.dialog().textContent, /^在浏览器里付款¥88.00关闭打开付款页$/);
});

test('a window that was closed gets no code, and a new one is not disturbed', async (t) => {
  let answer;
  const p = scan(t, { buy: () => new Promise((r) => { answer = r; }) });
  await p.start();
  await p.press('关闭');
  assert.equal(p.dialog(), undefined);
  await p.press('购买');
  answer({ payment: p.w.pay });
  await flush();
  assert.match(p.dialog().textContent, /^充值/);
  assert.ok(!p.code());
});

test('offline keeps the code, and nothing speaks of a failure', async (t) => {
  const p = scan(t, { ask: () => ({ error: { text: 'offline' } }) });
  await p.start();
  await p.tick(3000);
  assert.ok(p.code());
  assert.match(p.dialog().textContent, /剩余 2:57网络已断开，恢复后自动核对关闭$/);
  // It gives up when nobody can pay any more. The page goes on then.
  p.state.now = NOW + 32 * 60000;
  await p.tick(3000);
  const asked = calls.length;
  await p.tick(60000);
  assert.equal(calls.length, asked);
  assert.doesNotMatch(p.dialog().textContent, /失败|超时/);
});

test('a payment that is over can only be closed', async (t) => {
  let now = payment('8611'), opened = () => ({});
  const p = open(t, (m) => m === 'shop_get' ? shopOf() : m === 'shop_payment' ? { payment: now } : m === 'shop_buy' ? { payment: now } : m === 'shop_pay_in_browser' ? opened() : {});
  p.shop.open();
  await flush();
  await p.press('购买');
  await p.press('支付宝支付');
  // The browser cannot open it: the window finds out at once.
  opened = () => { now = { ...now, status: 'expired' }; throw new Error('这笔付款已结束，请刷新后查看'); };
  await p.press('打开付款页');
  assert.match(p.dialog().textContent, /付款已超时¥88.00关闭$/);
  const asked = calls.length;
  await p.tick(60000);
  assert.equal(calls.length, asked);
  await p.press('关闭');
  assert.equal(p.dialog(), undefined);
});

test('an unpaid payment is not listed, but the page looks again until its money is here', async (t) => {
  let page = shopOf({ pending: true });
  const p = open(t, (m) => m === 'shop_get' ? page : {});
  p.shop.open();
  await flush();
  assert.doesNotMatch(p.root.textContent, /付款/);
  page = shopOf({ results: [paid('8611')], balance: 8800 });
  await p.tick(5000);
  assert.deepEqual(p.notices.said, ['充值成功 ¥88.00']);
  const asked = calls.length;
  await p.tick(60000);
  assert.equal(calls.length, asked);
});

test('the window says what was bought before, and that is what the server compares', async (t) => {
  let page = shopOf({ pending: true, balance: 20000 });
  const p = open(t, (m) => m === 'shop_get' ? page : m === 'shop_buy' ? { error: { code: 'already_bought', text: '已经买过这件商品' } } : {});
  p.shop.open();
  await flush();
  await p.press('购买');
  assert.doesNotMatch(p.dialog().textContent, /已买过/);
  // Bought on the website while the window is open: the server is told of what it shows.
  page = shopOf({ pending: true, balance: 11200, lastOrder: 'ord_1', orders: [order()], products: [plus({ bought: 1, boughtAt: at(0) }), renewal] });
  await p.press('付款 ¥88.00');
  assert.equal(p.sent('shop_buy')[0].buy.seen.after, 'ord_0');
  assert.equal(p.dialog(), undefined);
  // Whatever became of that notice, the next window has it.
  await p.press('购买');
  assert.match(p.dialog().textContent, /已买过1 件 · \d\d-\d\d \d\d:\d\d价格/);
  await p.press('付款 ¥88.00');
  assert.equal(p.sent('shop_buy')[1].buy.seen.after, 'ord_1');
  // It goes by what was read for the window, not by what the list was drawn from.
  page = { ...page, lastOrder: 'ord_2', products: [plus({ bought: 2, boughtAt: at(1) }), renewal] };
  await p.press('购买');
  assert.match(p.dialog().textContent, /已买过2 件/);
  await p.press('付款 ¥88.00');
  assert.equal(p.sent('shop_buy')[2].buy.seen.after, 'ord_2');
  // A renewal is for one account and not a second one.
  page = { ...page, products: [plus(), { ...renewal, bought: 1, boughtAt: at(0) }] };
  await p.press('续费');
  assert.doesNotMatch(p.dialog().textContent, /已买过/);
});

test('a payment that was given back is over', async (t) => {
  const p = open(t, (m) => m === 'shop_get' ? shopOf() : m === 'shop_buy' ? { payment: payment('8611') } : m === 'shop_payment' ? { payment: payment('8611', { status: 'refunded' }) } : {});
  p.shop.open();
  await flush();
  await p.press('购买');
  await p.press('支付宝支付');
  await p.tick(3000);
  assert.match(p.dialog().textContent, /付款已退回¥88.00关闭$/);
  const asked = calls.length;
  await p.tick(60000);
  assert.equal(calls.length, asked);
});

test('money is still looked for after the server could not be reached', async (t) => {
  let page = shopOf();
  const p = open(t, (m) => m === 'shop_get' ? page : m === 'shop_buy' ? { payment: payment('8611') } : {});
  p.shop.open();
  await flush();
  await p.press('购买');
  await p.press('支付宝支付');
  page = { error: { text: '网络连接失败，请稍后重试' } };
  await p.press('关闭');
  assert.match(p.root.textContent, /重试/);
  await p.tick(5000);
  page = shopOf({ results: [paid('8611')], balance: 8800 });
  await p.tick(5000);
  assert.deepEqual(p.notices.said, ['充值成功 ¥88.00']);
  assert.match(p.root.textContent, /购买/);
  // A clear no is not asked again.
  page = shopOf({ pending: true });
  p.shop.refresh();
  await flush();
  page = { error: { code: 'client_shop_off', text: '客户端商店暂未开放，请在网站购买' } };
  p.shop.refresh();
  await flush();
  const asked = calls.length;
  await p.tick(60000);
  assert.equal(calls.length, asked);
});

test('money that was not on screen yet is not forgotten', async (t) => {
  const p = open(t, (m) => m === 'shop_get' ? shopOf({ results: [paid('8611')] }) : {});
  let show;
  p.notices.info = function (text, { id, onShown }) { this.said.push(id); show = onShown; };
  p.shop.open();
  await flush();
  assert.equal(p.sent('shop_seen').length, 0);
  p.shop.reset(); // somebody else signs in, and then the user is back
  p.shop.open();
  await flush();
  assert.deepEqual(p.notices.said, ['paid:8611', 'paid:8611']);
  show();
  assert.deepEqual(p.sent('shop_seen'), [{ no: '8611' }]);
  p.shop.refresh();
  await flush();
  assert.equal(p.notices.said.length, 2);
});

test('a payment runs out even while nobody answers', async (t) => {
  const p = open(t, (m) => { if (m === 'shop_payment') throw new Error('offline'); return m === 'shop_get' ? shopOf() : m === 'shop_buy' ? { payment: payment('8611', { expiresAt: at(0.001) }) } : {}; });
  p.shop.open();
  await flush();
  await p.press('购买');
  await p.press('支付宝支付');
  assert.match(p.dialog().textContent, /在浏览器里付款/);
  p.state.now = NOW + 4000;
  await p.tick(3600);
  assert.match(p.dialog().textContent, /付款已超时/);
  await p.press('关闭');
});

test('a payment has run out when the computer wakes up', async (t) => {
  for (const answer of [{ payment: payment('8611') }, { error: { text: 'offline' } }]) {
    const p = open(t, (m) => m === 'shop_get' ? shopOf() : m === 'shop_buy' ? { payment: payment('8611') } : m === 'shop_payment' ? answer : {});
    p.shop.open();
    await flush();
    await p.press('购买');
    await p.press('支付宝支付');
    p.state.now = NOW + 3600000; // and no timer has run
    await p.tick(3000);
    assert.match(p.dialog().textContent, /付款已超时/);
    await assert.rejects(p.press('打开付款页'), /no button/);
    p.shop.reset();
    t.mock.timers.reset();
  }
});

test('what the user clicked on has to be there still', async (t) => {
  let page;
  const p = open(t, (m) => m === 'shop_get' ? page : {});
  const sees = async (first, then, button) => {
    page = shopOf(first);
    p.shop.refresh();
    await flush();
    page = shopOf(then);
    p.notices.said.length = 0;
    await p.press(button);
  };
  const mine = { orders: [order()] };
  for (const [first, then, said] of [[{}, { products: [plus({ price: 9800 })] }, '商品有变动，请重新选择'], [{}, { products: [plus({ version: 4 })] }, '商品有变动，请重新选择'],
    [{}, { products: [plus({ stock: 0, allowQueue: false })] }, '商品有变动，请重新选择'], [{}, { products: [] }, '商品有变动，请重新选择']]) {
    await sees(first, then, '购买');
    assert.equal(p.dialog(), undefined, JSON.stringify(then));
    assert.deepEqual(p.notices.said, ['!' + said]);
    await p.press('购买').catch(() => {}); // now it is on screen
    if (p.dialog()) await p.press('取消');
  }
  for (const orders of [[], [order({ renewalId: 'ord_9' })], [order({ status: 'aftersale' })]]) {
    await sees(mine, { orders }, '续费');
    assert.deepEqual([p.dialog(), p.notices.said], [undefined, ['!订单有变动，请重新选择']]);
  }
  // More money or another order do not matter: the window says what it costs now.
  await sees({}, { balance: 9000, orders: [order({ id: 'ord_7', productId: 'p7' })] }, '购买');
  assert.match(p.dialog().textContent, /付款后余额¥2.00/);
});

test('what is missing follows the balance of this moment', async (t) => {
  let balance = 0;
  const p = open(t, (m) => m === 'shop_get' ? shopOf({ balance, orders: [order()] }) : {});
  p.shop.open();
  await flush();
  balance = 1200; // topped up on the website meanwhile
  await p.press('购买');
  assert.equal(p.input().value, '76.00');
  await p.press('取消');
  balance = 500;
  await p.press('续费');
  assert.equal(p.input().value, '75.00');
  await p.press('取消');
  // Without an answer there is no amount to go by.
  respond = () => ({ error: { text: '网络连接失败，请稍后重试' } });
  await p.press('购买');
  assert.equal(p.dialog(), undefined);
  assert.doesNotMatch(p.root.textContent, /¥/);
});

test('what cannot be read shows nothing from before', async (t) => {
  let answer = shopOf();
  const p = open(t, (m) => { if (answer instanceof Error) throw answer; return m === 'shop_get' ? answer : { error: { text: '网络连接失败，请稍后重试' } }; });
  for (const bad of [{ error: { text: '网络连接失败，请稍后重试' }, confirmed: false }, new Error('后台未就绪')]) {
    answer = shopOf();
    p.shop.open();
    await flush();
    assert.match(p.root.textContent, /¥88.00购买/);
    answer = bad;
    p.shop.open();
    await flush();
    assert.doesNotMatch(p.root.textContent, /购买/);
    assert.match(p.root.textContent, /重试/);
  }
  // A late answer to an earlier question does not come back either.
  const waits = [];
  respond = () => new Promise((r) => waits.push(r));
  p.shop.open();
  p.shop.open();
  waits[1]({ error: { text: '网络连接失败，请稍后重试' } });
  waits[0](shopOf());
  await flush();
  assert.doesNotMatch(p.root.textContent, /购买/);
  // Neither does it for whoever signs in next.
  p.shop.open();
  p.shop.reset();
  waits.at(-1)(shopOf({ products: [plus({ price: 777 })] }));
  await flush();
  p.shop.draw();
  assert.doesNotMatch(p.root.textContent, /7.77/);
});

test('a request without an answer keeps everything else back, until the server has said what came of it', async (t) => {
  for (const [what, topupOnly] of [['购买', undefined], ['充值', true]]) for (const answer of [{ checking: true }, new Error('操作超时')]) {
    const balance = topupOnly ? 0 : 10000;
    let state = shopOf({ balance });
    const p = open(t, (m) => { if (m === 'shop_get') return state; if (m === 'shop_buy') { state = { ...shopOf({ balance }), checking: true, topupOnly }; if (answer instanceof Error) throw answer; return answer; } return {}; });
    p.shop.open();
    await flush();
    await p.press(what);
    if (topupOnly) p.input().value = '20';
    await p.press(topupOnly ? '支付宝支付' : '付款 ¥88.00');
    assert.equal(p.dialog(), undefined);
    assert.match(p.root.textContent, new RegExp('正在核对上一次' + what));
    assert.ok(p.root.all().filter((n) => n.tagName === 'BUTTON').every((b) => b.disabled));
    p.notices.said.length = 0;
    state = { ...shopOf({ balance }), ended: true, topupOnly };
    await p.tick(5000);
    assert.deepEqual(p.notices.said, [`上次${what}没有完成，没有扣款`]);
    state = shopOf({ balance });
    await p.press(what);
    assert.ok(p.dialog());
    p.shop.reset();
    t.mock.timers.reset();
  }
  // It went through.
  let state = { ...shopOf(), order: { name: 'Plus' } };
  const p = open(t, () => state);
  p.shop.open();
  await flush();
  assert.deepEqual(p.notices.said, ['已购买「Plus」']);
});

test('what was paid while nobody looked is told once', async (t) => {
  const p = open(t, (m) => { if (m === 'shop_seen') throw new Error('not saved'); return m === 'shop_get' ? shopOf({ results: [paid('8611'), paid('8622', { amount: 5000 })] }) : {}; });
  const waits = [];
  p.notices.info = function (text, o) { this.said.push(text); waits.push(o?.wait); o.onShown(); };
  p.shop.open();
  await flush();
  assert.deepEqual([p.notices.said, waits], [['充值成功 ¥88.00', '充值成功 ¥50.00'], [true, true]]);
  p.shop.refresh();
  await flush();
  assert.equal(p.notices.said.length, 2);
});

test('a renewal that cannot be read afterwards does not stand in a queue', async (t) => {
  let sent = false;
  const p = open(t, (m) => { if (m === 'shop_get') { if (sent) throw new Error('offline'); return shopOf({ balance: 8000, orders: [order()] }); } if (m !== 'shop_buy') return {}; sent = true; return { order: order({ id: 'ord_2', name: 'Plus 续费', effect: 'exclusive_renew', status: 'queued', pending: true, cardEmail: '' }) }; });
  p.shop.open();
  await flush();
  await p.press('续费');
  assert.match(p.dialog().textContent, /a@example.test/, 'which account it is for');
  await p.press('付款 ¥80.00');
  assert.equal(p.sent('shop_buy')[0].buy.parentId, 'ord_1');
  assert.match(p.dialog().textContent, /续费成功/);
  assert.doesNotMatch(p.dialog().textContent, /排队/);
});

test('the popover leads to the renewal of one order', async (t) => {
  let checking = true;
  const p = open(t, (m) => m === 'shop_get' ? shopOf({ balance: 9000, orders: [order()], checking }) : {});
  // The answer is there before the window is, and an earlier purchase is not settled.
  p.state.shown = false;
  p.shop.open('renew:ord_1');
  await flush();
  assert.equal(p.dialog(), undefined);
  p.state.shown = true;
  p.shop.refresh();
  await flush();
  assert.equal(p.dialog(), undefined);
  checking = false;
  await p.tick(5000);
  assert.match(p.dialog().textContent, /续费a@example.testPlus · .* 到期价格¥80.00余额¥90.00付款后余额¥10.00/);
  await p.press('取消');
  p.shop.open('renew:ord_none');
  await flush();
  assert.equal(p.dialog(), undefined);
  // Somebody who turned to another page is not followed there.
  p.state.shown = false;
  p.shop.open('renew:ord_1');
  await flush();
  p.state.shown = true;
  p.shop.open();
  await flush();
  assert.equal(p.dialog(), undefined);
});

test('the window can be closed while the result is read', async (t) => {
  let hold = false;
  const p = open(t, (m) => m === 'shop_get' ? hold ? new Promise(() => {}) : shopOf({ balance: 10000 }) : m === 'shop_buy' ? (hold = true, { order: { id: 'ord_1', name: 'Plus 独享账号', effect: 'exclusive', status: 'queued', ahead: 0 } }) : {});
  p.shop.open();
  await flush();
  await p.press('购买');
  await p.press('付款 ¥88.00');
  assert.match(p.dialog().textContent, /已付款，正在排队Plus 独享账号下一个完成/);
  await p.press('完成');
  assert.equal(p.dialog(), undefined);
});

test('a renewal from the popover does not miss a page that was read too early', async (t) => {
  const p = open(t, (m) => m === 'shop_get' ? shopOf({ balance: 8000, orders: [order()] }) : {});
  p.state.shown = false;
  p.shop.open('renew:ord_1');
  await flush();
  p.state.shown = true;
  p.shop.draw(); // the snapshot says so, and nobody asks for a refresh
  await flush();
  assert.match(p.dialog().textContent, /续费a@example.test/);
});

test('a click during a read reads again, and a new user need not wait for it', async (t) => {
  const waits = [];
  let read = () => shopOf();
  const p = open(t, (m) => m === 'shop_get' ? read() : {});
  p.shop.open();
  await flush();
  read = () => new Promise((resolve) => waits.push(resolve));
  p.shop.refresh(); // as when the window comes to the front
  await flush();
  await p.press('购买');
  await p.press('购买');
  waits[0](shopOf());
  waits[1](shopOf());
  await flush();
  assert.equal(p.dialog(), undefined, 'only the last read counts');
  waits[2](shopOf({ balance: 8900 }));
  await flush();
  assert.match(p.dialog().textContent, /付款后余额¥1.00/);
  await p.press('取消');
  p.shop.reset();
  read = () => shopOf({ balance: 9000 });
  p.shop.open();
  await flush();
  await p.press('购买');
  waits.at(-1)(shopOf({ balance: 0 }));
  await flush();
  assert.match(p.dialog().textContent, /付款后余额¥2.00/);
});

test('closing the window forgets the password and stops asking', async (t) => {
  const p = open(t, (m) => m === 'shop_get' ? shopOf({ balance: 10000, confirmed: false }) : { payment: payment('8611', { amount: 2000 }), confirmed: true });
  p.shop.open();
  await flush();
  await p.press('购买');
  const field = p.input();
  field.value = 'secret';
  p.shop.reset();
  assert.equal(field.value, '');
  p.shop.open();
  await flush();
  await p.press('充值');
  p.input().value = '20';
  await p.press('支付宝支付');
  assert.deepEqual(p.sent('shop_buy')[0], { amount: 2000, password: '' });
  assert.match(p.dialog().textContent, /在浏览器里付款¥20.00/);
  p.shop.reset();
  const asked = calls.length;
  await p.tick(30000);
  assert.equal(calls.length, asked);
  assert.equal((win.listeners.focus || []).length, 0);
});

test('a late answer cannot speak for a new window', async (t) => {
  for (const late of [{ payment: payment('8611'), confirmed: true }, new Error('offline'), { error: { code: 'payment_unclear', text: 'x' } }]) {
    let settle;
    const p = open(t, (m) => m === 'shop_get' ? shopOf() : m === 'shop_buy' ? new Promise((ok, no) => { settle = () => late instanceof Error ? no(late) : ok(late); }) : {});
    p.shop.open();
    await flush();
    await p.press('购买');
    await p.press('支付宝支付');
    p.shop.reset();
    p.shop.open();
    await flush();
    await p.press('充值');
    settle();
    await flush();
    assert.deepEqual([p.notices.said, p.sent('shop_pay_in_browser')], [[], []]);
    assert.match(p.dialog().textContent, /充值金额/);
    p.shop.reset();
    t.mock.timers.reset();
  }
});

test('what came of a lost request is told even if the page is read again meanwhile', async (t) => {
  const waits = [];
  const p = open(t, (m) => m === 'shop_get' ? new Promise((r) => waits.push(r)) : {});
  p.shop.open();
  p.shop.refresh();
  waits[0]({ ...shopOf(), order: { name: 'Plus' } });
  waits[1](shopOf());
  await flush();
  assert.deepEqual(p.notices.said, ['已购买「Plus」']);
  // But not to the next user.
  p.shop.refresh();
  p.shop.reset();
  waits[2]({ ...shopOf(), order: { name: 'Pro' } });
  await flush();
  assert.equal(p.notices.said.length, 1);
});
