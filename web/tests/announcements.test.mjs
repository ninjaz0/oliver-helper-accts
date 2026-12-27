import { test } from 'node:test';
import assert from 'node:assert/strict';
import { safeAnnouncementLink, announcementDetail } from '../announcements.js';
import { announcementList } from '../admin/announcements.js';

test('announcement detail displays the actual HTTPS destination and treats everything else as text', () => {
  for (const invalid of ['http://example.org', 'https:///example.org', '//example.org', 'javascript:void(0)',
    'https://a@b.test', 'https://@b.test', 'https://a.test/\\path', 'https://a.test/\nb', 'https://a.test/\u202eb']) {
    assert.equal(safeAnnouncementLink(invalid), '');
    assert.doesNotMatch(announcementDetail({ link: invalid }), /<a /);
  }
  const html = announcementDetail({ title: '<button>', body: '<b>第一行</b>\n第二行', link: 'HTTPS://EXAMPLE.ORG/p?a=1&b=2' });
  assert.match(html, /&lt;button&gt;/);
  assert.match(html, /&lt;b&gt;第一行&lt;\/b&gt;\n第二行/);
  assert.ok(html.includes('href="https://example.org/p?a=1&amp;b=2" target="_blank" rel="noopener noreferrer">https://example.org/p?a=1&amp;b=2 ↗'));
});

test('console uses inclusive start, exclusive end, Beijing time and explicit withdrawal', () => {
  const item = { title: '<i>公告', level: 'normal', startsAt: '2026-12-26T16:00:00Z', expiresAt: '2026-12-27T16:00:00Z', audience: 'all', reads: 5 };
  const render = (now, extras) => announcementList([{ ...item, ...extras }], now, 0, false);
  const start = Date.parse(item.startsAt);
  assert.match(render(start - 1), /取消定时/);
  assert.match(render(start), /进行中.*&lt;i&gt;公告.*12\/27 00:00.*已读人数">5/s);
  assert.doesNotMatch(render(Date.parse(item.expiresAt)), /编辑|撤回/);
  assert.doesNotMatch(render(start, { withdrawnAt: item.startsAt }), /编辑|撤回/);
});
