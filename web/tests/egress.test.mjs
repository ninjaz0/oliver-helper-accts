import assert from 'node:assert/strict';
import { test } from 'node:test';
import { APIError } from '../api.js';
import { beijing, createExitModel, credit, currentRow, deviceOptions, exitCell, exitNotes, recordRow } from '../admin/egress.js';

const at = '2026-12-21T16:30:05.120Z';
const seen = (family, ip, extra = {}) => ({ family, state: 'seen', ip, record: family, lastSeen: at, place: { country: '中国', region: '浙江', city: '杭州', version: 'DBIP-City-Lite 2026-12-01' }, ...extra });
const record = (extra = {}) => ({
  id: 7, deviceId: 'd1', deviceName: 'MacBook', family: 4, kind: 'address', event: 'first',
  start: at, end: '2026-12-21T16:40:05.000Z', ip: '223.5.5.42', ...extra,
});
const present = (ip, extra = {}) => ({
  serverTime: at, revision: 1, entries: [], geo: { loaded: false },
  devices: [{ id: 'd1', name: 'MacBook', os: 'darwin', active: true, families: [seen(4, ip), { family: 6, state: 'unknown', since: at }] }], ...extra,
});
const page = (extra = {}) => ({ records: [record({ id: 4, open: true })], total: 1, revision: 1, ...extra });

// server answers each request when the test says so.
function server(t) {
  const calls = [];
  const ask = (kind) => (params, { signal }) => new Promise((resolve, reject) => {
    const call = { kind, params, signal, answer: resolve, fail: (status, message = 'x') => reject(new APIError(message, status)) };
    signal.addEventListener('abort', () => reject(new APIError('请求已取消', 0)));
    calls.push(call);
  });
  const s = { calls, clock: 0, painted: 0, denied: 0 };
  s.model = createExitModel({
    client: { egressCurrent: ask('current'), egressHistory: ask('history') },
    changed: () => { s.painted++; }, denied: () => { s.denied++; }, now: () => s.clock,
  });
  s.next = async (kind) => {
    const i = calls.findIndex((c) => c.kind === kind);
    assert.notEqual(i, -1, `no ${kind} request`);
    return calls.splice(i, 1)[0];
  };
  s.settle = () => new Promise((resolve) => { setImmediate(resolve); });
  s.reply = async (kind, body) => { (await s.next(kind)).answer(body); await s.settle(); };
  t.after(() => s.model.close());
  return s;
}

async function opened(t, target = { tenantId: 'anna' }) {
  const s = server(t);
  s.model.open(target);
  await s.reply('history', page());
  await s.reply('current', present('223.5.5.42'));
  assert.equal(s.calls.length, 0);
  return s;
}

test('another user is shown without anything of the one before, however late that arrives', async (t) => {
  const s = server(t);
  s.model.open({ tenantId: 'anna' });
  const [late, lateHistory] = [await s.next('current'), await s.next('history')];
  s.model.open({ tenantId: 'berta' });
  assert.ok(late.signal.aborted && lateHistory.signal.aborted);
  late.answer(present('1.1.1.1'));
  lateHistory.answer(page());
  await s.settle();
  assert.equal(s.model.current, null);
  assert.equal(s.model.history.page, null);
  await s.reply('current', present('2.2.2.2'));
  assert.equal(s.model.current.devices[0].families[0].ip, '2.2.2.2');
  s.model.close();
  assert.equal(JSON.stringify(s.model).includes('2.2.2.2'), false);
});

test('the first read of a screen is an access, those that follow are refreshes', async (t) => {
  const s = server(t);
  s.model.open({ tenantId: 'anna', deviceId: 'd1' });
  const first = await s.next('current');
  assert.deepEqual(first.params, { tenantId: 'anna', poll: false });
  const history = await s.next('history');
  assert.deepEqual(history.params, { tenantId: 'anna', deviceId: 'd1', family: 0, days: 180, limit: 20, cursor: '', poll: false });
  s.model.read(true);
  assert.equal(s.calls.length, 0, 'requests overlap');
  first.answer(present('1.1.1.1'));
  await s.settle();
  s.model.read(true);
  assert.equal((await s.next('current')).params.poll, true);
});

test('an unchanged address moves the last sighting on without reading the history again', async (t) => {
  const s = await opened(t);
  s.model.read(true);
  const later = '2026-12-21T17:00:00.000Z';
  await s.reply('current', present('223.5.5.42', { devices: [{ id: 'd1', families: [seen(4, '223.5.5.42', { lastSeen: later })] }] }));
  assert.equal(s.calls.length, 0);
  assert.equal(s.model.history.page.records[0].end, later);
});

const offset = ms => new Date(Date.parse(at) + ms).toISOString();
const day = 86400000;

test('an expired device and the last revision disappear together, even with a history read in flight', async (t) => {
  const s = server(t);
  s.model.open({ tenantId: 'anna', deviceId: 'old' });
  const last = page({ records: [record({ deviceId: 'old', start: offset(-180 * day), end: offset(3000 - 180 * day) })] });
  await s.reply('history', last);
  await s.reply('current', present('', { devices: [], past: [{ id: 'old' }] }));
  assert.equal(s.model.history.deviceId, 'old');
  s.model.read(true);
  await s.reply('current', present('', { devices: [], past: [{ id: 'old' }], revision: 2 }));
  const late = await s.next('history');
  s.model.read(true);
  await s.reply('current', { serverTime: offset(5000) });
  late.answer(last);
  await s.settle();
  assert.ok(late.signal.aborted);
  assert.equal(s.model.history.deviceId, '');
  assert.equal(JSON.stringify(s.model).includes('223.5.5.42'), false);
  assert.equal(s.calls[0].params.deviceId, '');
  assert.equal(s.calls[0].params.poll, false, 'a broader device selection needs a separate audit event');
  await s.reply('history', { total: 0, records: [] });
  s.model.read(true);
  await s.reply('current', { serverTime: offset(10000) });
  assert.equal(s.calls.length, 0, 'an absent revision is zero');
});

test('the first page moves with the server clock, including previous addresses and half-open gaps', async (t) => {
  const s = await opened(t);
  s.model.filter({ days: 1 });
  const start = offset(-day + 1000);
  const end = offset(-day + 5000);
  const before = { ip: '192.0.2.11', lastSeen: start };
  await s.reply('history', page({ asOf: at, total: 5, records: [
    record({ id: 1, before }),
    record({ id: 2, start, end, before }),
    record({ id: 3, start, end, kind: 'gap', ip: undefined }),
    record({ id: 4, start, kind: 'gap', ip: undefined, open: true, end: '' }),
    record({ id: 5, start, end: start, ip: '192.0.2.12' }),
  ] }));
  s.model.read(true);
  await s.reply('current', present('', { devices: [], serverTime: offset(5000) }));
  const h = s.model.history;
  assert.deepEqual(h.page.records.map(r => r.id), [1, 2, 4]);
  assert.equal(h.page.total, 3);
  assert.ok(!h.page.records[0].startedBeforeWindow);
  for (const r of h.page.records.slice(1)) {
    assert.equal(r.start, end);
    assert.equal(r.startedBeforeWindow, true);
  }
  assert.doesNotMatch(JSON.stringify(h), /192\.0\.2\.1[12]/);
  assert.equal(s.calls[0]?.params.poll, true, 'refill without waiting for a revision bump');
  await s.reply('history', page({ records: [], total: 0 }));
  s.model.read();
  await s.reply('current', present('', { devices: [], serverTime: offset(6000) }));
  assert.equal(s.calls[0]?.kind, 'history', 'manual refresh checks history even without a revision bump');
});

test('an older page pins its short filter, but still loses expired data during a failed refresh', async (t) => {
  const s = await opened(t);
  s.model.filter({ days: 1 });
  await s.reply('history', page({ asOf: at, next: 'old', total: 2 }));
  s.model.turn(1);
  const start = offset(1000 - day);
  await s.reply('history', page({ asOf: at, from: offset(-day), total: 2, records: [record({ start, end: start })] }));
  s.model.read(true);
  await s.reply('current', present('', { devices: [], serverTime: offset(5000) }));
  assert.equal(s.model.history.page.records.length, 1);
  s.clock += 179 * day;
  s.model.read(true);
  (await s.next('current')).fail(503);
  await s.settle();
  assert.deepEqual(s.model.history.page.records, []);
  assert.equal(s.model.history.trail.length, 2);
  assert.doesNotMatch(JSON.stringify(s.model), /223\.5\.5\.42/);
});

test('a late history response never repaints expired addresses, and revision zero resets the page', async (t) => {
  const s = server(t);
  s.model.open({ tenantId: 'anna' });
  await s.reply('current', present('', { devices: [], serverTime: offset(5000) }));
  const start = offset(-180 * day + 1000);
  await s.reply('history', page({ asOf: at, records: [record({ start, end: start })] }));
  assert.deepEqual(s.model.history.page.records, []);
  s.model.read(true);
  await s.reply('current', { serverTime: offset(10000) });
  assert.equal(s.calls[0]?.kind, 'history');
  await s.reply('history', page({ records: [], total: 0, revision: undefined }));
  assert.equal(s.model.history.revision, 0);
});

test('new records reload the first page and only announce themselves on an older one', async (t) => {
  const s = await opened(t);
  s.model.read(true);
  await s.reply('current', present('5.5.5.5', { revision: 2 }));
  assert.equal(s.calls[0].params.poll, true);
  await s.reply('history', page({ revision: 2, next: 'older', total: 30 }));

  s.model.turn(1);
  const turned = await s.next('history');
  assert.equal(turned.params.cursor, 'older');
  assert.equal(turned.params.poll, false);
  turned.answer(page({ records: [record({ id: 1 })], revision: 2, total: 30 }));
  await s.settle();
  s.model.read(true);
  await s.reply('current', present('6.6.6.6', { revision: 3 }));
  assert.equal(s.calls.length, 0, 'an older page was replaced');
  assert.equal(s.model.history.news, true);
  assert.equal(s.model.history.page.records[0].id, 1);

  s.model.turn(0);
  const back = await s.next('history');
  assert.equal(back.params.cursor, '');
  back.answer(page({ revision: 3 }));
  await s.settle();
  assert.equal(s.model.history.news, false);
  s.model.filter({ family: 6 });
  assert.equal((await s.next('history')).params.family, 6);
});

test('a failed refresh hides the present addresses and keeps the history with a note', async (t) => {
  const s = await opened(t);
  s.model.read(true);
  (await s.next('current')).fail(503, '出口观测暂不可读');
  await s.settle();
  assert.equal(s.model.current, null);
  assert.equal(s.model.history.page.records.length, 1);
  assert.match(exitNotes(s.model), /出口观测暂不可读。最近一次成功读取于 00:30:05/);
  s.model.read(true);
  await s.reply('current', present('223.5.5.42'));
  assert.equal(exitNotes(s.model), '');

  // The server does not answer, or the page was hidden for long.
  s.model.read(true);
  s.clock = 60000;
  s.model.read(true);
  assert.equal(s.model.current, null);
  assert.equal(s.calls.length, 1);
  // The file is there, but nothing can be read from it.
  await s.reply('current', { problem: '观测库无法打开', serverTime: at });
  assert.equal(s.model.failed, '观测库无法打开');
});

test('a history that could not be read comes back by itself', async (t) => {
  const s = server(t);
  s.model.open({ tenantId: 'anna' });
  (await s.next('history')).fail(503, '出口观测暂不可读');
  await s.reply('current', present('223.5.5.42'));
  assert.equal(s.model.history.page, null);
  assert.match(s.model.history.failed, /暂不可读/);
  s.model.read(true);
  await s.reply('current', present('223.5.5.42'));
  await s.reply('history', page());
  assert.equal(s.model.history.failed, '');
  assert.equal(s.model.history.page.records.length, 1);
});

test('a server that records nothing says so in the device list, and is asked again', async (t) => {
  const s = server(t);
  s.model.open({ devices: ['d1'] });
  await s.reply('current', { problem: '没有配置观测入口，出口 IP 没有在记录', serverTime: at });
  assert.equal(s.model.current, null);
  assert.match(exitNotes(s.model), /usage-note--warn.*没有配置观测入口，出口 IP 没有在记录。/);
  s.clock += 5000;
  s.model.read(true);
  await s.reply('current', present('1.1.1.1'));
  assert.equal(exitNotes(s.model), '');
});

test('without any device the list still says that nothing is recorded', async (t) => {
  const s = server(t);
  s.model.open({ devices: [] });
  const first = await s.next('current');
  assert.deepEqual(first.params, { poll: false });
  first.answer({ problem: '没有配置观测入口，出口 IP 没有在记录', serverTime: at });
  await s.settle();
  assert.match(exitNotes(s.model), /没有配置观测入口，出口 IP 没有在记录。/);
  s.model.read(true);
  await s.reply('current', { serverTime: at, entries: [{ family: 4, state: 'problem', reason: '入口证书无效' }], geo: { loaded: false } });
  assert.match(exitNotes(s.model), /IPv4 观测入口异常.*入口证书无效/);
  // The first computer appears: the next refresh asks for it.
  s.model.target.devices = ['d1'];
  s.model.read(true);
  const next = await s.next('current');
  assert.equal(next.params.deviceIds, 'd1');
  next.answer(present('1.1.1.1'));
  await s.settle();
  assert.equal(s.model.current.devices.length, 1);
});

test('a session without the role loses all addresses at once', async (t) => {
  const s = await opened(t);
  s.model.read(true);
  (await s.next('current')).fail(403, '无权限');
  await s.settle();
  assert.equal(s.denied, 1);
  assert.equal(s.model.current, null);
  assert.equal(s.model.history.page, null);
});

test('a late history response cannot restore addresses after a refusal', async (t) => {
  for (const state of [401, 403, 404, 409]) {
    const s = await opened(t);
    s.model.filter({ days: 7 });
    const history = await s.next('history');
    s.model.read(true);
    const current = await s.next('current');
    current.fail(state, '不可查看');
    await s.settle();
    history.answer(page());
    await s.settle();
    assert.ok(history.signal.aborted, String(state));
    assert.equal(s.model.history.page, null);
    assert.equal(s.model.history.busy, false);
    assert.equal(s.model.signedIn, null);
    assert.equal(JSON.stringify(s.model).includes('223.5.5.42'), false);
  }
});

test('a refused history request also cancels a pending current read', async (t) => {
  const s = server(t);
  s.model.open({ tenantId: 'anna' });
  const current = await s.next('current');
  (await s.next('history')).fail(403, '无权限');
  await s.settle();
  current.answer(present('1.1.1.1'));
  await s.settle();
  assert.ok(current.signal.aborted);
  assert.equal(s.model.current, null);
  assert.equal(s.denied, 1);
});

test('a duplicate-only last page retains the Back action and no old address', async (t) => {
  const s = server(t);
  s.model.open({ tenantId: 'anna' });
  await s.reply('history', page({ next: 'last' }));
  await s.reply('current', present('1.1.1.1'));
  s.model.turn(1);
  s.model.turn(1);
  assert.equal(s.calls.length, 1);
  await s.reply('history', page({ records: [record({ id: 4, startedBeforeWindow: true })] }));
  assert.deepEqual(s.model.history.page.records, []);
  assert.equal(s.model.history.trail.length, 2);
  assert.equal(JSON.stringify(s.model.history).includes('223.5.5.42'), false);
  s.model.turn(-1);
  await s.reply('history', page());
  assert.equal(s.model.history.page.records.length, 1);
  assert.equal(s.model.history.seen.size, 0);
});

test('a segment clipped during paging appears once, including after going back or refiltering', async (t) => {
  const s = server(t);
  s.model.open({ tenantId: 'anna' });
  const first = page({ records: [record({ id: 2 })], total: 2, next: 'second' });
  await s.reply('history', first);
  await s.reply('current', present('223.5.5.42'));
  const clipped = page({ records: [record({ id: 2, startedBeforeWindow: true })], total: 2, next: 'third' });
  const older = page({ records: [record({ id: 1, startedBeforeWindow: true })], total: 2 });
  s.model.turn(1);
  await s.reply('history', clipped);
  assert.equal(s.calls[0]?.params.cursor, 'third');
  await s.reply('history', older);
  assert.deepEqual(s.model.history.page.records.map((r) => r.id), [1]);
  s.model.turn(-1);
  assert.equal(s.calls[0].params.cursor, '');
  await s.reply('history', first);
  s.model.turn(1);
  await s.reply('history', page({ records: [...clipped.records, ...older.records], total: 2 }));
  assert.deepEqual(s.model.history.page.records.map((r) => r.id), [1]);
  s.model.filter({ deviceId: 'd1' });
  await s.reply('history', clipped);
  assert.deepEqual(s.model.history.page.records.map((r) => r.id), [2]);
});

test('a long device list is read in parts', async (t) => {
  const s = server(t);
  const devices = Array.from({ length: 150 }, (_, i) => `d${i}`);
  s.model.open({ devices });
  const first = await s.next('current');
  assert.equal(first.params.deviceIds.split(',').length, 100);
  assert.equal(first.params.poll, false);
  first.answer(present('1.1.1.1'));
  await s.settle();
  const second = await s.next('current');
  assert.equal(second.params.deviceIds, devices.slice(100).join(','));
  assert.equal(second.params.poll, false);
  second.answer(present('2.2.2.2'));
  await s.settle();
  assert.equal(s.model.current.devices.length, 2);
});

test('states are told apart and full addresses are shown', () => {
  const long = '2408:8240:320:4:a9dc:405c:848f:393e';
  const both = exitCell([seen(4, '223.5.5.42', { place: undefined }), seen(6, long)]);
  assert.match(both, /223\.5\.5\.42.*地区未知/s);
  assert.match(both, new RegExp(`${long}</code>.*中国 · 浙江 · 杭州`, 's'));
  assert.match(exitCell([seen(4, '1.1.1.1', { place: { country: '中国', region: '上海', city: '上海' } }), { family: 6, state: 'waiting' }]), />中国 · 上海<.*本轮待测/s);
  // IPv6 without an entry is not part of the deployment.
  const only = exitCell([seen(4, '1.1.1.1'), { family: 6, state: 'unconfigured' }]);
  assert.ok(only.includes('1.1.1.1') && !only.includes('IPv6'), only);
  assert.doesNotMatch(currentRow({ name: 'PC', families: [{ family: 4, state: 'stopped' }, { family: 6, state: 'unconfigured' }] }), /IPv6|未配置/);
  assert.match(exitCell([{ family: 4, state: 'unconfigured' }, { family: 6, state: 'unconfigured' }]), /入口未配置/);
  for (const [state, label] of [['unknown', '本轮未知'], ['stopped', '已停止'], ['never', '未上报']]) {
    const same = exitCell([{ family: 4, state }, { family: 6, state }]);
    assert.ok(same.includes(label) && !same.includes('IPv'), same);
    assert.match(exitCell([seen(4, '1.1.1.1'), { family: 6, state }]), new RegExp(`IPv6</span>.*${label}`, 's'));
  }
  assert.match(currentRow({ name: '<b>', os: 'darwin', families: [{ family: 6, state: 'unknown', since: at }] }), /&lt;b&gt;.*macOS.*未收到有效样本，自 12-22 00:30:05 起/s);
  assert.equal(beijing(at), '2026-12-22 00:30:05');
  assert.equal(beijing(''), '');
});

test('records explain changes, gaps and cut starts without inventing anything', () => {
  const before = { ip: '1.1.1.1', lastSeen: '2026-12-21T16:29:00.000Z' };
  const changed = recordRow(record({ event: 'change', before }), true);
  assert.match(changed, /地址变化.*MacBook · 已退出.*223\.5\.5\.42.*前次地址.*1\.1\.1\.1.*前次末见.*2026-12-22 00:29:00.*首次看到.*末次看到.*00:40:05/s);
  assert.match(recordRow(record({ event: 'resume', before })), /恢复观测，地址已变/);
  assert.match(recordRow(record({ event: 'resume', before: { ...before, ip: '223.5.5.42' } })), /<b>恢复观测<\/b>/);
  const gap = recordRow(record({ kind: 'gap', event: 'gap', ip: undefined, before }));
  assert.match(gap, /观测断档.*至 00:40:05.*无观测.*断档开始.*恢复时间/s);
  assert.match(recordRow(record({ kind: 'gap', event: 'absent', ip: undefined, open: true, end: '' })), /未观测到.*持续至今.*尚未恢复/s);
  const cut = recordRow(record({ startedBeforeWindow: true, before }));
  assert.match(cut, /窗口前已观测.*窗口起点/s);
  assert.doesNotMatch(cut, /1\.1\.1\.1|首次看到/);
  // The end of an open segment is filled in, the row itself does not change.
  assert.equal(recordRow(record({ open: true })), recordRow(record({ open: true, end: at })));
  assert.doesNotMatch(recordRow(record({ deviceName: '<img src=x>' })), /<img/);
});

test('devices of the same name are told apart and region data is credited', () => {
  const options = deviceOptions({ devices: [{ id: 'dev_aaaaaaaaaaaa1', name: 'PC' }], past: [{ id: 'dev_bbbbbbbbbbbb2', name: 'PC' }, { id: 'dev_cccccccccccc3', name: 'PC' }] }, 'dev_cccccccccccc3');
  assert.match(options, />PC<.*>PC · 已退出 · dev_bbb.*>PC · 已退出 · dev_ccc/s);
  assert.equal(options.match(/selected/g).length, 1);
  assert.match(credit({ loaded: true, version: 'DBIP-City-Lite 2026-12-01', stale: true }), /db-ip\.com.*creativecommons\.org\/licenses\/by\/4\.0.*2026-12-01.*已过期/s);
  assert.match(credit({ loaded: false, problem: '尚未安装地区库' }), /^尚未安装地区库，地区暂时未知/);
  assert.match(credit({ loaded: false, problem: '地区库缺少 IPv6 数据' }), /^地区库缺少 IPv6 数据，/);
  assert.match(exitNotes({ current: { entries: [{ family: 4, state: 'problem', reason: '入口证书无效' }] } }), /IPv4 观测入口异常，部分设备可能暂时没有出口 IP。原因：入口证书无效。/);
});
