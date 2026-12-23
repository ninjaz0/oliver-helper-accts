import assert from 'node:assert/strict';
import { test } from 'node:test';
import { clientUpdatesHTML, deviceRows, releaseActions, trialState, versionText } from '../admin/client-updates.js';

const fixture = (policy = {}, extra = {}) => ({
  policy: { all: 0, ...policy },
  releases: [{ build: 720, version: '0.7.2', notes: '<b>x</b>', platforms: ['darwin-arm64', 'windows-amd64'] }, { build: 710, version: '0.7.1', notes: '', platforms: ['darwin-arm64'] },
    { build: 730, version: '', notes: '', platforms: [], problem: '签名或文件不正确，不能推送' }],
  devices: [], counts: {}, ...extra,
});
const act = (d, build) => releaseActions(d, d.releases.find((r) => r.build === build));

test('a release goes to insiders first and to everybody only after it worked on each system', () => {
  const people = (policy, extra) => fixture(policy, { insiders: 2, ...extra });
  assert.equal(act(fixture(), 720).act, undefined);
  assert.match(act(fixture(), 720).note, /没有内测用户/);
  assert.equal(act(people(), 720).act, 'test');
  const trials = (mac, win) => [{ os: 'darwin', computers: mac[0], updated: mac[1] }, { os: 'windows', computers: win[0], updated: win[1] }];
  const trying = people({ test: 720 }, { trials: trials([1, 1], [1, 0]) });
  assert.equal(act(trying, 720).act, undefined);
  assert.match(act(trying, 720).note, /Mac 1 台已更新，等待 Windows 更新成功/);
  assert.equal(act(trying, 710).act, undefined);
  trying.trials = trials([1, 1], [2, 1]);
  assert.equal(act(trying, 720).act, 'all');
  // Nobody has a computer to try it on: possible, but the page says so.
  trying.trials = trials([1, 1], [0, 0]);
  assert.equal(act(trying, 720).act, 'all');
  assert.match(act(trying, 720).note, /内测用户没有可用的 Windows 电脑/);
  assert.deepEqual(trialState(trying, trying.releases[0]).absent, ['Windows']);
  trying.trials = trials([0, 0], [0, 0]);
  assert.equal(act(trying, 720).act, undefined);
  assert.equal(act(people({ all: 720 }), 720).act, undefined);
  assert.equal(act(people(), 730).act, undefined);
  assert.match(act(people({ held: 720, heldWhy: '3 台电脑更新后无法启动' }), 720).note, /3 台/);
});

test('the page puts trouble first and escapes what it is told', () => {
  const d = fixture({ all: 710 }, {
    counts: { undone: 1, legacy: 2, current: 1 },
    devices: [
      { deviceName: 'ok', tenantName: 'A', status: 'current', build: 710, platform: 'darwin-arm64', lastSeenAt: 9 },
      { deviceName: '<img>', tenantName: 'B', status: 'undone', result: 'undone', reason: '新版本启动后意外退出', build: 700, platform: 'windows-amd64', lastSeenAt: 1 },
      { deviceName: 'CLI', tenantName: 'C', status: 'legacy', build: 710, os: 'darwin', lastSeenAt: 5 },
    ],
  });
  assert.deepEqual(deviceRows(d).map((x) => x.status), ['undone', 'legacy', 'current']);
  const html = clientUpdatesHTML(d);
  assert.ok(!html.includes('<img>') && !html.includes('<b>x</b>'));
  assert.match(html, /新版本启动后意外退出/);
  assert.match(html, /不能自动更新/);
  assert.match(html, /data-update-act="hold"/);
  assert.doesNotMatch(html, /停用旧版|恢复允许使用|data-update-act="legacy"/);
  assert.equal(versionText(d, 0), '无');
  assert.ok(!clientUpdatesHTML(fixture()).includes('data-update-act="hold"'));
});
