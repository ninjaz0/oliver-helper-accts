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
