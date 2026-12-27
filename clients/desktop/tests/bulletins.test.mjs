import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import { test } from 'node:test';

// Exercise the production selection and clock logic without loading Wails.
const source = (await readFile(new URL('../frontend/bulletins.js', import.meta.url), 'utf8'))
  .replace(/^import .* from '\.\/ui\.js';$/m, '');
const { bulletinState, announcementURL } = await import('data:text/javascript;base64,' + Buffer.from(source).toString('base64'));

const start = 10000;
const server = Date.parse('2026-12-28T12:00:00Z');
const stamp = ms => new Date(server + ms).toISOString();
const incident = { kind: 'incident', id: 'a', action: 'openai_status', level: 'outage', text: 'ChatGPT', expiresAt: stamp(20000) };
const notice = { kind: 'announcement', id: 'b', action: 'detail', level: 'important', revision: 1, text: '维护', expiresAt: stamp(5000) };
function snapshot() {
  return { enrolled: true, config: { deviceId: 'device' }, bulletins: {
    sentAt: start, until: start + 30000, serverTime: stamp(0),
    announcementsVersion: 'v', hasAnnouncements: true, moreAnnouncements: 2,
    banners: [notice, incident], openaiStatus: { ...incident, expiresAt: stamp(12000) },
  } };
}

test('only one of each kind, incident first, with server time and the earlier incident deadline', () => {
  const s = snapshot();
  s.bulletins.banners.unshift({ ...notice, level: 'normal' }, { ...incident, action: 'detail' });
  const shown = bulletinState(s, start, 0);
  assert.deepEqual(shown.rows, [incident, notice]);
  assert.equal(shown.until, start + 5000);
  assert.equal(shown.more, 2);
  assert.deepEqual(bulletinState(s, start + 5000, 0).rows, [incident]);
  const end = bulletinState(s, start + 12000, 0);
  assert.deepEqual(end.rows, []);
  assert.equal(end.history, true);
});

test('old servers, lost identity, old reads after offline or wake, suspended and failed snapshots', () => {
  const s = snapshot();
  for (const changed of [{ bulletins: undefined }, { stale: true }, { view: { lifecycle: { readOnly: true } } }, { busy: true }, { enrolled: false }]) {
    assert.equal(bulletinState({ ...s, ...changed }, start, 0), undefined);
  }
  assert.equal(bulletinState(s, start + 30000, 0), undefined);
  assert.equal(bulletinState(s, start - 1, 0), undefined);
  assert.equal(bulletinState(s, start + 10, start), undefined);
  s.bulletins.hasAnnouncements = false;
  s.bulletins.openaiStatus.id = 'old';
  assert.deepEqual(bulletinState(s, start, 0).rows, []);
  assert.equal(bulletinState(s, start, 0).history, false);
});

test('links show the destination passed to the system browser', () => {
  assert.equal(announcementURL('https://EXAMPLE.org/hello'), 'https://example.org/hello');
  for (const url of [null, 'http://localhost', '//example.org', 'javascript:void(0)', 'https://user@example.org', 'https://x\\y', 'https://x\n.y']) {
    assert.equal(announcementURL(url), '');
  }
});
