import assert from 'node:assert/strict';
import { test } from 'node:test';
import { api } from '../api.js';
import { createOverview } from '../admin/overview.js';
import { createVisits, scripts, visitsHTML } from '../admin/churn.js';

const now = Date.parse('2026-12-26T08:00:00Z') / 1000;
const ago = n => now - n * 86400;
const first = { id: 'u1', name: '<小雨>', kind: 'first', plan: 'plus', start: ago(4), end: ago(-24), errors: 2 };
const idle = { id: 'u2', name: '木棉', kind: 'idle', frequency: 2, days: 16, last: ago(8), end: ago(-10), plan: 'pro' };
const expired = { id: 'u3', name: '山野', kind: 'expired', end: ago(2), renewals: 3 };
const data = { items: [first, idle, expired], total: 6, offset: 0, expired: 6, renewed: 4, now };

test('the live overview inserts the three visits independently of the urgent count', t => {
  const workspace = { innerHTML: '' };
  let urgent;
  const previous = globalThis.document;
  globalThis.document = { title: 'test' };
  t.mock.method(api, 'mailCodes', () => new Promise(() => {}));
  const overview = createOverview({ workspace: () => workspace, snapshot: () => ({ accounts: [], tenants: [], summary: {} }),
    clock: { now: () => now * 1000 }, onCount: n => { urgent = n; }, onTitle() {},
    visits: () => visitsHTML({ data, summary: true }) });
  t.after(() => { overview.reset(); globalThis.document = previous; });
  t.mock.method(Date, 'now', () => 1);
  overview.render(true);
  assert.equal(urgent, 0);
  assert.match(workspace.innerHTML, /待回访[^]*本月到期 6 人，续了 4 人[^]*登录报错 2 次[^]*8 天没用[^]*连续续费 3 次[^]*7 天内到期/);
  assert.doesNotMatch(workspace.innerHTML, /<小雨>|优惠券/);
  assert.match(workspace.innerHTML, /&lt;小雨&gt;/);
});

test('empty, retries, pagination, private scripts and contact recovery', () => {
  assert.equal(visitsHTML({ summary: true, data: { items: [], total: 0 } }), '');
  assert.equal(visitsHTML({ summary: true, data: { loading: true } }), '');
  assert.match(visitsHTML({ failed: true, data }), /重试/);
  const html = visitsHTML({ data, chosen: idle });
  assert.match(html, /上次使用 Codex[^]*用过 16 天[^]*联系话术/);
  assert.match(html, /下一页/);
  assert.match(html, /Pro/);
  for (const text of Object.values(scripts)) assert.doesNotMatch(text, /@|小雨|木棉|山野|u1|u2|u3/);
  const contacted = { ...first, kind: 'contacted', contacted: now, until: ago(-14) };
  assert.match(visitsHTML({ history: true, data: { ...data, items: [contacted], total: 1 } }), /恢复提醒/);
  assert.match(visitsHTML({ summary: true, data: { items: [], total: 0 }, mark: contacted }), /撤销/);
});

test('leaving the admin view discards an outstanding summary', async t => {
  let finish;
  t.mock.method(api, 'visits', () => new Promise(resolve => { finish = resolve; }));
  const visits = createVisits({ workspace: new EventTarget(), redraw() { assert.fail('late redraw'); } });
  visits.enter('overview');
  visits.enter('');
  finish(data);
  await Promise.resolve();
  assert.equal(visits.summary(), '');
});

test('a failed summary recovers after a minute and stops retrying on exit', async t => {
  t.mock.timers.enable({ apis: ['setTimeout'] });
  let calls = 0;
  t.mock.method(api, 'visits', async () => {
    if (++calls === 1) throw Object.assign(new Error('unavailable'), { status: 503 });
    return data;
  });
  const visits = createVisits({ workspace: new EventTarget(), redraw() {} });
  visits.enter('overview');
  await Promise.resolve();
  assert.match(visits.summary(), /重试/);
  t.mock.timers.tick(59999);
  assert.equal(calls, 1);
  t.mock.timers.tick(1);
  await Promise.resolve();
  assert.match(visits.summary(), /待回访/);
  visits.enter('');
  t.mock.timers.tick(60000);
  assert.equal(calls, 2);
});

test('clipboard write starts during the click before the audit request', async t => {
  const calls = [];
  const row = { ...first, version: 'current' };
  const mockGlobal = (name, value) => {
    const original = Object.getOwnPropertyDescriptor(globalThis, name);
    Object.defineProperty(globalThis, name, { value, configurable: true });
    t.after(() => original ? Object.defineProperty(globalThis, name, original) : delete globalThis[name]);
  };
  mockGlobal('window', { isSecureContext: true });
  mockGlobal('navigator', { clipboard: { writeText: async text => calls.push(text) } });
  t.mock.method(api, 'visits', async () => ({ ...data, items: [row] }));
  let failure, rejectAudit;
  t.mock.method(api, 'visitAction', async (id, action, version) => {
    calls.push([id, action, version]);
    if (action === 'mark') return { mark: 'contact', until: ago(-14) };
    if (failure === 'slow') return new Promise((_, reject) => { rejectAudit = reject; });
    if (failure) throw { status: failure };
    return row;
  });
  const visits = createVisits({ workspace: new EventTarget(), redraw() {}, toast: msg => calls.push(msg) });
  t.after(() => visits.enter(''));
  visits.enter('overview');
  await Promise.resolve();
  const pending = visits.click({ dataset: { visit: 'copy', id: row.id } });
  assert.equal(calls[0], scripts.first);
  await pending;
  assert.deepEqual(calls, [scripts.first, [row.id, 'copy', row.version], '已复制']);
  failure = 409;
  await visits.click({ dataset: { visit: 'copy', id: row.id } });
  assert.match(calls.at(-1), /客户状态已变化/);
  failure = 503;
  await visits.click({ dataset: { visit: 'copy', id: row.id } });
  assert.match(calls.at(-1), /已复制，操作记录写入失败/);

  failure = 'slow';
  const copying = visits.click({ dataset: { visit: 'copy', id: row.id } });
  await new Promise(resolve => setImmediate(resolve));
  assert.equal(calls.at(-1), '已复制');
  await visits.click({ dataset: { visit: 'mark', id: row.id } });
  assert.deepEqual(calls.at(-1), [row.id, 'mark', row.version]);
  assert.match(visits.summary(), /已联系「/);
  rejectAudit({ status: 503 });
  await copying;
  await new Promise(resolve => setImmediate(resolve));
  assert.match(calls.at(-1), /操作记录写入失败/);
});
