import test from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { USAGE_STATUS } from '../format.js';

const source = readFileSync(new URL('../admin/app.js', import.meta.url), 'utf8');
const body = source.slice(source.indexOf('export function renderUsageDevices'), source.indexOf('function toEpochMsSafe'));
const format = await import('../format.js');
const names = ['esc', 'labelled', 'fmtDateTime', 'fmtRelative', 'fmtSystem', 'fmtExactInt', 'fmtDurationCompact', 'shortID', 'toISOTime', 'USAGE_STATUS'];
const render = new Function(...names, 'toEpochMsSafe', `${body.replace('export ', '')}; return renderUsageDevices;`)(...names.map(n => format[n]), v => Date.parse(v) || 0);
const pc = (over = {}) => ({ deviceId: 'd1', deviceName: 'MacBook-Pro', os: 'darwin', createdAt: '2026-12-20T02:03:00Z', tenantId: 't', tenantName: '林', status: 'ok', current: true, collectorVersion: '0.7.2', coveredSeconds24h: 29160, lastSyncAt: '', statusReportedAt: new Date().toISOString(), ...over });
const text = html => html.replace(/<[^>]+>/g, ' ').replace(/\s+/g, ' ');

test('only a real loss is marked, and it comes first', () => {
  const html = render([pc({ deviceName: 'Fine' }), pc({ deviceName: 'Off', status: 'idle', current: false, statusReportedAt: new Date(Date.now() - 2 * 86400e3).toISOString() }), pc({ deviceName: 'Loses', status: 'missed', droppedOutbox: 60 })]);
  assert.equal(html.match(/badge--warn/g).length, 1);
  assert.ok(html.indexOf('Loses') < html.indexOf('Fine') && html.indexOf('Fine') < html.indexOf('Off'));
  assert.match(text(html), /有漏记 60 次请求没记上/);
  assert.match(text(html), /没在用 8 小时 6 分 截至 2 天前/);
  assert.match(text(html), /正常 8 小时 6 分 还没有/);
  assert.match(text(render([pc({ droppedOutbox: 60 })])), /正常 60 次请求没记上/);
  assert.doesNotMatch(render([pc({ droppedOutbox: 60 })]), /badge--warn/);
  assert.match(text(render([pc({ status: 'missed', current: false, collectorVersion: '', coveredSeconds24h: 0, statusReportedAt: '' })])), /有漏记 — 还没有/);
});

test('computers of one name differ by the day they signed in', () => {
  assert.doesNotMatch(render([pc(), pc({ deviceId: 'd2', tenantId: 'u', tenantName: '王' })]), /登录/);
  assert.equal(render([pc(), pc({ deviceId: 'd2', createdAt: '2026-12-24T09:00:00Z' })]).match(/12-\d\d \d\d:\d\d 登录/g).length, 2);
});

test('no words of the protocol reach the page', () => {
  const html = Object.keys(USAGE_STATUS).concat('revoked').map(status => render([pc({ status })])).join('');
  assert.doesNotMatch(text(html), /revoked|partial|active|idle|missed|paused|部分覆盖|采集/);
});
