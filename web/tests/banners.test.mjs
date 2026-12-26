import { test } from 'node:test';
import assert from 'node:assert/strict';
import { bannerHTML, visibleBanners } from '../banners.js';
import { incidentHTML } from '../admin/openai-status.js';

const at = Date.UTC(2026, 11, 26);
const incident = { id: 'a', kind: 'incident', action: 'openai_status', level: 'outage', text: '故障', expiresAt: new Date(at + 1).toISOString() };
const note = { ...incident, id: 'b', kind: 'announcement', action: 'detail', level: 'normal', dismissible: true };

test('one incident precedes one announcement, important first, no expired or unknown actions', () => {
  const rows = [note, { ...note, id: 'c', level: 'important' }, { ...incident, id: 'd', level: 'degraded' }, incident];
  assert.deepEqual(visibleBanners(rows, at).map(v => v.id), ['a', 'c']);
  assert.deepEqual(visibleBanners(rows, at + 1), []);
  assert.deepEqual(visibleBanners([null, {}, { ...incident, action: 'custom' }, { ...note, expiresAt: '' }], at), []);
  assert.match(bannerHTML(note), /data-bulletin="dismiss"/);
  assert.doesNotMatch(bannerHTML({ ...incident, dismissible: true }), /dismiss/);
});

test('status and preview only show escaped text, the destination is fixed', () => {
  const text = '<em>test</em>';
  const html = bannerHTML({ ...incident, text, compactText: text, url: 'https://example.invalid/' });
  assert.match(html, /href="https:\/\/status\.openai\.com\/"/);
  assert.doesNotMatch(html, /example.invalid|<em>/);
  const manual = { ...incident, text };
  const content = incidentHTML({ manual, audience: 'all', problem: '读取失败' });
  assert.match(content, /管理员提醒，&lt;em&gt;/);
  assert.match(content, /提前结束/);
  assert.match(content, /读取失败/);
  assert.doesNotMatch(incidentHTML({ audience: 'off' }), /手动提醒/);
});
