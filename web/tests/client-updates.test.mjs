import assert from 'node:assert/strict';
import { test } from 'node:test';
import { clientUpdatesHTML, deviceRows, releaseActions, versionText } from '../admin/client-updates.js';

const fixture = (policy = {}, extra = {}) => ({
  policy: { all: 0, testers: [], ...policy },
  releases: [{ build: 720, version: '0.7.2', notes: '<b>x</b>', platforms: ['darwin-arm64', 'windows-amd64'] }, { build: 710, version: '0.7.1', notes: '', platforms: ['darwin-arm64'] },
    { build: 730, version: '', notes: '', platforms: [], problem: '签名或文件不正确，不能推送' }],
  devices: [], counts: {}, ...extra,
});
const act = (d, build) => releaseActions(d, d.releases.find((r) => r.build === build));

test('a release goes to testers first and to everybody only after it worked', () => {
  assert.equal(act(fixture(), 720).act, undefined);
  assert.match(act(fixture(), 720).note, /先选择试用用户/);
  assert.equal(act(fixture({ testers: ['t'] }), 720).act, 'test');
  const trying = fixture({ testers: ['t'], test: 720 });
  assert.equal(act(trying, 720).act, undefined);
  assert.equal(act(trying, 710).act, undefined);
  trying.devices = [{ result: 'updated', resultBuild: 720 }];
  assert.equal(act(trying, 720).act, 'all');
  assert.equal(act(fixture({ all: 720, testers: ['t'] }), 720).act, undefined);
  assert.equal(act(fixture({ testers: ['t'] }), 730).act, undefined);
  assert.match(act(fixture({ testers: ['t'], held: 720, heldWhy: '3 台电脑更新后无法启动' }), 720).note, /3 台/);
});

test('the page puts trouble first and escapes what it is told', () => {
  const d = fixture({ all: 710, testers: ['t'], blockLegacy: false }, {
    counts: { undone: 1, legacy: 2, current: 1 },
    devices: [
      { deviceName: 'ok', tenantName: 'A', status: 'current', build: 710, platform: 'darwin-arm64', lastSeenAt: 9 },
      { deviceName: '<img>', tenantName: 'B', status: 'undone', result: 'undone', reason: '新版本启动后意外退出', build: 700, platform: 'windows-amd64', lastSeenAt: 1 },
      { deviceName: 'old', tenantName: 'C', status: 'legacy', build: 0, os: 'darwin', lastSeenAt: 5 },
    ],
  });
  assert.deepEqual(deviceRows(d).map((x) => x.status), ['undone', 'legacy', 'current']);
  const html = clientUpdatesHTML(d);
  assert.ok(!html.includes('<img>') && !html.includes('<b>x</b>'));
  assert.match(html, /新版本启动后意外退出/);
  assert.match(html, /0\.6\.0 或更早/);
  assert.match(html, /data-update-act="hold"/);
  assert.match(html, /停用旧版/);
  assert.equal(versionText(d, 0), '无');
  assert.ok(!clientUpdatesHTML(fixture()).includes('data-update-act="hold"'));
});
