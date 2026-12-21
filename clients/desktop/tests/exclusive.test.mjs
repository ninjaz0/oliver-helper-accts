import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import { test } from 'node:test';

class Element {
  dataset = {};
  classList = { add() {} };
  attrs = {};
  children = [];
  constructor(tag) { this.tag = tag; }
  setAttribute(k, v) { this.attrs[k] = v; }
  getAttribute(k) { return this.attrs[k]; }
  hasAttribute(k) { return k in this.attrs; }
  removeAttribute(k) { delete this.attrs[k]; }
  addEventListener(k, fn) { this[k] = fn; }
  append(...nodes) { this.children.push(...nodes); }
  get text() { return this.children.map(n => n.text ?? n).join(''); }
  all() { return [this, ...this.children.flatMap(n => n instanceof Element ? n.all() : [])]; }
}
globalThis.Node = Element;
globalThis.document = { documentElement: new Element('html'), createElement: tag => new Element(tag),
  createElementNS: (_, tag) => new Element(tag), createTextNode: value => ({ text: value }) };
const calls = [];
globalThis.window = { attachErrorLog() {}, Call: { ByName: (...args) => calls.push(args) }, Events: { On() {} } };
const source = (await readFile(new URL('../frontend/ui.js', import.meta.url), 'utf8'))
  .replace("import { Call, Events } from '/wails/runtime.js';", 'const {Call, Events} = window;')
  .replace("export { NoticeQueue } from './notices.js';", '');
const { exclusiveRows, exclusiveExhausted, stampSnapshot, createSession } = await import('data:text/javascript;base64,' + Buffer.from(source).toString('base64'));
const now = Date.parse('2026-12-21T10:00:00Z');
const card = { id: 'a', email: '<img src=x onerror=alert(1)>', status: 'assigned', planType: 'pro',
  endsAt: '2026-12-23T10:00:00Z', quota: [{seconds: 604800, remaining: 0}] };
const view = { installedEmail: 'local@example.test', exclusiveAllExhausted: true,
  exclusiveAccounts: [{ ...card, id: 'b', email: 'next@example.test' }, { ...card, isCurrent: true }] };
const texts = rows => rows.map(row => row.text).join(' ');
const nodes = rows => rows.flatMap(row => row.all());

test('exclusive card uses text nodes, separate local identity and exact quota windows', () => {
  const rows = exclusiveRows(view, null, null, now);
  const text = texts(rows);
  for (const value of [card.email, '正在使用 · 已耗尽', '剩 2 天', 'Pro', '周额度 已耗尽', '重置时间待更新', '到期',
    '本机正在使用：local@example.test', '当前账号额度已用完，暂无已核实可用的替代账号']) assert.ok(text.includes(value), value);
  assert.ok(!text.includes('5 小时'), 'Pro has no 5-hour window');
  assert.ok(!nodes(rows).some(n => n.tag === 'img'));
  assert.match(exclusiveRows({}, null, null, now)[0].text, /暂无可用账号，请联系管理员/);
});

test('current card first, exhausted cards labelled and not offered', () => {
  const list = exclusiveRows(view, null, null, now).find(row => row.attrs.role === 'list');
  assert.equal(list.children.length, 2);
  assert.ok(list.children.every(item => item.attrs.role === 'listitem'));
  assert.ok(list.children[0].text.startsWith(card.email), 'current card is listed first');
  assert.ok(list.children[1].text.includes('已耗尽'));
  assert.ok(!nodes(exclusiveRows(view, null, null, now)).some(n => n.tag === 'button' && n.text.includes('切换')));
  assert.equal(exclusiveExhausted({ planType: 'plus', quota: [{ seconds: 18000, remaining: 0, resetAt: '2026-12-21T09:00:00Z' }, { seconds: 604800, remaining: 40 }] }, now), false);
  assert.equal(exclusiveExhausted({ planType: 'plus', quota: [{ seconds: 18000, remaining: 0, resetAt: '2026-12-21T12:00:00Z' }, { seconds: 604800, remaining: 40 }] }, now), true);
});

test('a quota error keeps the windows that are still valid', () => {
  const plus = { ...card, id: 'p', isCurrent: true, planType: 'plus', quotaError: '额度已重置，请重新核验',
    quotaUpdatedAt: '2026-12-21T09:30:00Z', quota: [{ seconds: 604800, remaining: 80.46, resetAt: '2026-12-25T10:00:00Z' }] };
  const text = texts(exclusiveRows({ exclusiveAccounts: [plus] }, null, null, now));
  for (const value of ['5 小时 · 待更新', '周额度 80.5%', '重置', '额度已重置，请重新核验', '上次读数']) assert.ok(text.includes(value), value);
});

test('no automatic switch without a usable card', () => {
  const expired = { ...card, endsAt: '2026-12-20T10:00:00Z', quota: [] };
  const rows = exclusiveRows({ exclusiveAccounts: [expired] }, null, null, now);
  assert.ok(!nodes(rows).some(n => n.attrs.role === 'switch'));
  assert.ok(texts(rows).includes('已到期'));
});

test('expiry and countdown follow the server clock, not the local one', () => {
  const snap = stampSnapshot({ view: { serverTime: '2026-12-23T09:59:30Z',
    exclusiveAccounts: [{ ...card, isCurrent: true, quota: [{ seconds: 604800, remaining: 50 }] }] } });
  const text = texts(exclusiveRows(snap.view, null, null));
  assert.ok(text.includes('剩 30 秒') || text.includes('剩 29 秒'), text);
});

test('exclusive switch and preference send only selected ID or boolean', async () => {
  const requests = [];
  const open = { ...view, exclusiveAllExhausted: false,
    exclusiveAccounts: [{ ...card, isCurrent: true }, { ...card, id: 'b', email: 'next@example.test', quota: [{ seconds: 604800, remaining: 50 }] }] };
  const render = busy => nodes(exclusiveRows(open, busy, (_, fn) => { requests.push(fn()); return true; }, now));
  const buttons = render(null).filter(n => n.tag === 'button');
  assert.equal(buttons.length, 2);
  buttons[0].click();
  await buttons[1].click({ stopPropagation() {} });
  await Promise.all(requests);
  assert.deepEqual(calls.map(c => c.slice(1)), [['set_exclusive_current', { id: 'b' }], ['set_exclusive_auto_switch', { enabled: true }]]);
  assert.ok(render('exclusive:b').some(n => n.tag === 'button' && n.disabled && n.text.includes('切换中')));
  const toggle = render('exclusive-auto').find(n => n.attrs.role === 'switch');
  assert.equal(toggle.disabled, false, 'the switch keeps focus during its own write');
  assert.equal(toggle, render(null).find(n => n.attrs.role === 'switch'), 'one switch node across renders');
  assert.equal(open.exclusiveAccounts[1].isCurrent, undefined);
});

test('a card without a current reading is not called available', () => {
  const unknown = { ...card, id: 'u', quota: [] };
  const failed = { ...card, id: 'f', quota: [], quotaError: '额度读取失败' };
  const live = { ...card, id: 'l', quota: [{ seconds: 604800, remaining: 50 }] };
  const items = exclusiveRows({ exclusiveAccounts: [unknown, failed, live] }, null, null, now)
    .find(row => row.attrs.role === 'list').children;
  const of = id => items.find(item => item.text.includes(id === 'l' ? '50%' : id === 'f' ? '额度读取失败' : '额度待更新')).text;
  assert.ok(of('u').includes('额度未知') && !of('u').includes('可用'), of('u'));
  assert.ok(of('f').includes('额度未知') && !of('f').includes('可用'), of('f'));
  assert.ok(of('l').includes('可用'), of('l'));
  assert.ok(items.every(item => item.all().some(n => n.tag === 'button')), 'every live card can still be selected');
  assert.ok(texts(exclusiveRows(view, null, null, now)).includes('有账号恢复额度后会自动使用'));
});

test('a paused device says a switch does not change this computer', () => {
  const live = { ...card, isCurrent: true, quota: [{ seconds: 604800, remaining: 50 }] };
  const hint = v => texts(exclusiveRows(v, null, null, now)).includes('本机已暂停托管');
  assert.ok(hint({ exclusiveAccounts: [live], exclusivePaused: true }));
  assert.ok(!hint({ exclusiveAccounts: [live] }));
  assert.ok(!hint({ exclusiveAccounts: [{ ...live, endsAt: '2026-12-20T10:00:00Z' }], exclusivePaused: true }), 'no card to switch to');
});

// Keep last: the session hook stays set for the rest of this file.
test('an expired card waits for a snapshot instead of redrawing every second', () => {
  const delays = [];
  const real = globalThis.setTimeout;
  globalThis.setTimeout = (_, ms) => { delays.push(ms); return 0; };
  try {
    createSession(() => {});
    exclusiveRows({ exclusiveAccounts: [{ ...card, endsAt: '2026-12-21T09:59:00Z' }] }, null, null, now);
    exclusiveRows({ exclusiveAccounts: [{ ...card, endsAt: '2026-12-21T10:00:30Z' }] }, null, null, now);
  } finally {
    globalThis.setTimeout = real;
    createSession(null);
  }
  assert.deepEqual(delays, [60000, 1000]);
});
