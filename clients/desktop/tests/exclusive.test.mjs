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
  addEventListener(k, fn) { this[k] = fn; }
  append(...nodes) { this.children.push(...nodes); }
  get text() { return this.children.map(n => n.text ?? n).join(''); }
  all() { return [this, ...this.children.flatMap(n => n instanceof Element ? n.all() : [])]; }
}
globalThis.Node = Element;
globalThis.document = { documentElement: new Element('html'), createElement: tag => new Element(tag),
  createElementNS: (_, tag) => new Element(tag), createTextNode: value => ({ text: value }) };
const calls = [];
globalThis.window = { attachErrorLog() {}, Call: { ByName: (...args) => calls.push(args) } };
const source = (await readFile(new URL('../frontend/ui.js', import.meta.url), 'utf8'))
  .replace("import { Call, Events } from '/wails/runtime.js';", 'const {Call} = window;')
  .replace("export { NoticeQueue } from './notices.js';", '');
const { exclusiveRows } = await import('data:text/javascript;base64,' + Buffer.from(source).toString('base64'));
const now = Date.parse('2026-12-21T10:00:00Z');
const card = { id: 'a', email: '<img src=x onerror=alert(1)>', status: 'assigned', planType: 'pro',
  endsAt: '2026-12-23T10:00:00Z', quota: [{seconds: 604800, remaining: 0}] };
const view = { installedEmail: 'local@example.test', exclusiveAllExhausted: true,
  exclusiveAccounts: [{ ...card, isCurrent: true }, { ...card, id: 'b', email: 'next@example.test' }] };

test('exclusive card uses text nodes, separate local identity and exact quota windows', () => {
  const rows = exclusiveRows(view, null, null, now);
  const text = rows.map(row => row.text).join(' ');
  for (const value of [card.email, '正在使用', '剩余 2 天', 'Pro', '5 小时剩余 未知', '周额度剩余 0%', '本机正在使用：local@example.test', '所有账号额度都已用完，等待重置']) assert.ok(text.includes(value), value);
  assert.ok(!rows.flatMap(row => row.all()).some(n => n.tag === 'img'));
  assert.match(exclusiveRows({}, null, null, now)[0].text, /暂无可用账号，请联系管理员/);
});

test('exclusive switch and preference send only selected ID or boolean', async () => {
  const requests = [];
  const render = busy => exclusiveRows(view, busy, (_, fn) => requests.push(fn()), now).flatMap(r => r.all());
  const buttons = render(null).filter(n => n.tag === 'button');
  assert.equal(buttons.length, 2);
  buttons[0].click();
  buttons[1].click({ stopPropagation() {} });
  await Promise.all(requests);
  assert.deepEqual(calls.map(c => c.slice(1)), [['set_exclusive_current', { id: 'b' }], ['set_exclusive_auto_switch', { enabled: true }]]);
  assert.ok(render('exclusive:b').some(n => n.tag === 'button' && n.disabled && n.text.includes('切换中')));
  assert.equal(view.exclusiveAccounts[1].isCurrent, undefined);
});
