import assert from 'node:assert/strict';
import { test } from 'node:test';
import { snapshotFreshness } from '../freshness.js';
import {
  api, APIError, consumeSessionChangeNotice, createLatestRequest, createServerClock, createStatePoller, setUnauthorizedHandler, watchSessionChanges,
} from '../api.js';

test('non-2xx preserves only whitelisted metadata and HTTP status', async t => {
  const data = { error: '冲突', code: 'pool_enforced', impact: { count: 2 }, imported: [], failed: 0,
    currentStatus: 'active', details: [{ line: 1 }], token: 'discard', status: 500 };
  t.mock.method(globalThis, 'fetch', async () => Response.json(data, { status: 409 }));
  await assert.rejects(api.importAccounts({}), error => {
    assert.ok(error instanceof APIError);
    assert.equal(error.status, 409);
    assert.equal(error.message, data.error);
    assert.equal(error.token, undefined);
    for (const field of ['code', 'impact', 'imported', 'failed', 'details', 'currentStatus']) {
      assert.deepEqual(error[field], data[field]);
    }
    return true;
  });
});

test('no answer from the server points at the network, not at the service', async t => {
  const message = '连不上服务器，请检查网络或代理后重试';
  const answers = [
    [async () => { throw new TypeError('Failed to fetch'); }, 0],
    [async () => new Response('<title>登录网络</title>', { headers: { 'Content-Type': 'text/html' } }), 200],
    [async () => new Response('{', { headers: { 'Content-Type': 'application/json' } }), 200],
  ];
  for (const [answer, status] of answers) {
    const fetch = t.mock.method(globalThis, 'fetch', answer);
    await assert.rejects(api.state(), { message, status });
    fetch.mock.restore();
  }
});

test('wave 2 routes preserve scope, encode IDs and keep transport options out of payloads', async t => {
  const calls = [];
  t.mock.method(globalThis, 'fetch', async (path, init) => {
    calls.push([init.method, path, init.body && JSON.parse(init.body)]);
    return Response.json({});
  });
  await api.getUsageReport({ tenantId: 'a&b', view: 'customer', includeEstimated: false });
  await api.getBudgetEligibility('x');
  await api.postPortalCheckUsage({ tenantId: 'x', force: true });
  await api.getPoolDeletePreview('a/b');
  await api.postPoolMembershipPreview('p', ['a']);
  await api.getTenantPoolUnbindPreview('a/b', 'p?');
  await api.deletePool('p', { expectedDigest: 'd' });
  await api.getImportReceipt('a/b');
  await api.listSwapRequests({ tenantId: 'x' });
  await api.listAuditLogs({ offset: 1 });
  await api.listReports({ limit: 3 });
  await api.releaseGrant('g', { expectedStatus: 'standby', timeoutMs: 500 });
  await api.releaseGrant('b', { force: true, timeoutMs: 500 });
  await api.rotateGrant('g', '', { expectedStatus: 'standby' });
  await api.rotateGrant('b', 'target');
  assert.deepEqual(calls, [
    ['GET', '/api/usage/report?granularity=day&tenantId=a%26b&view=customer&includeEstimated=0', undefined],
    ['GET', '/api/budgets/eligibility?tenantId=x', undefined],
    ['POST', '/api/portal/check-usage?tenantId=x', { force: true }],
    ['GET', '/api/pools/a%2Fb/delete-preview', undefined],
    ['POST', '/api/pools/p/membership-preview', { accountIds: ['a'] }],
    ['GET', '/api/tenants/a%2Fb/pools/p%3F/unbind-preview', undefined],
    ['DELETE', '/api/pools/p?expectedDigest=d', undefined],
    ['GET', '/api/import-receipts/a%2Fb', undefined],
    ['GET', '/api/swap-requests?tenantId=x', undefined],
    ['GET', '/api/audit-logs?offset=1', undefined],
    ['GET', '/api/reports?limit=3', undefined],
    ['POST', '/api/grants/g/release', { expectedStatus: 'standby', force: false }],
    ['POST', '/api/grants/b/release', { force: true }],
    ['POST', '/api/grants/g/rotate', { targetAccountId: '', expectedStatus: 'standby' }],
    ['POST', '/api/grants/b/rotate', { targetAccountId: 'target' }],
  ]);
});

test('request identity survives A → B → A and abort', () => {
  const manager = createLatestRequest();
  const a = manager.next('a'), b = manager.next('b'), c = manager.next('a');
  assert.ok(a.signal.aborted && b.signal.aborted && !manager.isCurrent(a));
  assert.ok(manager.isCurrent(c));
  manager.abort();
  assert.ok(c.signal.aborted && !manager.isCurrent(c));
});

test('server clock brackets a slow response and handles sleep, skew, rollback and late samples', () => {
  let tick = 0, wall = 86400000;
  const base = Date.parse('2026-12-20T15:59:59Z');
  const clock = createServerClock({ wall: () => wall, monotonic: () => tick });
  assert.equal(clock.uncertaintyMs(), Infinity);
  assert.ok(clock.record(new Date(base).toISOString(), 10, 3210));
  assert.equal(clock.now(), base + 1600);
  assert.equal(clock.uncertaintyMs(), 1600);
  assert.ok(clock.inBand(base + 1900));
  assert.ok(!clock.inBand(base + 3201));
  wall += 3600000;
  const afterSleep = clock.now();
  assert.equal(afterSleep, base + 3601600);
  wall -= 86400000;
  tick += 10;
  assert.ok(clock.now() >= afterSleep);
  assert.equal(clock.record(new Date(base - 100).toISOString(), 0, 5000), false);
  assert.equal(clock.record('bad', 1, 2), false);
  assert.ok(clock.record(new Date(base + 3603000).toISOString(), 4000, 4010));
  assert.equal(clock.uncertaintyMs(), 5);
});

test('refresh coalesces, reports adoption and cannot resurrect a stopped session', async t => {
  const seen = [], pending = [];
  const poller = createStatePoller({ onSnapshot: s => seen.push(s), loadState: ({ signal }) =>
    new Promise(resolve => pending.push({ resolve, signal })) });
  poller.start();
  t.after(poller.stop);
  const first = poller.refresh(), second = poller.refresh(), third = poller.refresh();
  assert.equal(pending.length, 1);
  pending[0].resolve('old');
  await Promise.resolve();
  assert.equal(pending.length, 2);
  pending[1].resolve('fresh');
  assert.equal((await first).adopted, false);
  assert.equal((await second).adopted, false);
  assert.deepEqual(await third, { ok: true, version: 3, adopted: true, error: null });
  const old = poller.refresh();
  poller.start();
  assert.equal(pending[2].signal.aborted, true);
  pending[2].resolve('wrong identity');
  assert.equal((await old).adopted, false);
  assert.deepEqual(seen, ['fresh']);
  assert.equal(poller.status.lastSyncedAt, null);
});

test('silent failures publish health, preserve last success and recover', async t => {
  const changes = [];
  let failure;
  const poller = createStatePoller({ onSnapshot() {}, onStatusChange: s => changes.push(s),
    loadState: async () => { if (failure) throw failure; return {}; } });
  poller.start();
  t.after(poller.stop);
  await poller.refresh();
  failure = new APIError('offline', 0);
  await poller.refresh(true);
  const response = await poller.refresh(true);
  assert.equal(response.error, failure);
  assert.deepEqual(poller.status, { lastSyncedAt: changes[0].lastSyncedAt, offline: true,
    stale: true, slow: false, consecutiveFailures: 2, lastError: failure });
  failure = null;
  await poller.refresh();
  assert.equal(changes.length, 4);
  assert.ok(!poller.status.stale && !poller.status.offline && !poller.status.lastError);
});

// A page as somebody sees it: what the banner says after every step.
async function watched(t) {
  t.mock.timers.enable({ apis: ['setTimeout', 'Date'], now: 1e12 });
  const reads = [], page = { hidden: false, banner: '', reads };
  const poller = createStatePoller({ canPoll: () => !page.hidden && !page.dialog, onSnapshot() {},
    onStatusChange: (s) => { page.banner = snapshotFreshness(s, Date.now()).banner; },
    loadState: ({ signal }) => new Promise((resolve, reject) => {
      reads.push({ signal, ok: () => resolve({}), fail: () => reject(new APIError('offline', 0)) });
      signal.addEventListener('abort', () => reject(new APIError('cancelled', 0)));
    }) });
  t.after(poller.stop);
  const settle = async () => { for (let i = 0; i < 12; i++) await Promise.resolve(); };
  Object.assign(page, {
    poller,
    async answer(how) { reads.at(-1)[how](); await settle(); return page.banner; },
    async after(ms) {
      for (; ms > 0; ms -= 1000) { t.mock.timers.tick(Math.min(ms, 1000)); await settle(); }
      return page.banner;
    },
    async back() { page.hidden = false; poller.wake(); await settle(); return page.banner; },
    // The clock goes on while the computer sleeps, timers do not.
    sleep(ms) { t.mock.timers.setTime(Date.now() + ms); },
    async late(ms) { await page.after(ms - 1); page.sleep(6000); return page.after(1); },
  });
  poller.start();
  poller.refresh();
  await page.answer('ok');
  return page;
}

test('coming back after five minutes reads again without a word', async t => {
  const page = await watched(t);
  page.hidden = true;
  assert.equal(await page.after(300000), '');
  assert.equal(page.reads.length, 1, 'nothing is read out of sight');
  assert.equal(await page.back(), '');
  assert.equal(page.reads.length, 2);
  assert.equal(await page.after(9000), '', 'a slow answer is waited for');
  assert.equal(await page.answer('ok'), '');
  assert.equal(page.poller.status.stale, false);
});

test('coming back, one failed read is retried quietly, and what failed before does not count', async t => {
  const page = await watched(t);
  await page.after(8000);
  assert.equal(await page.answer('fail'), '');
  page.hidden = true;
  await page.after(300000);
  await page.back();
  assert.equal(await page.answer('fail'), '');
  await page.after(8000);
  assert.equal(page.reads.length, 4);
  assert.equal(await page.answer('ok'), '');
  await page.after(8000);
  assert.equal(await page.answer('fail'), '', 'the count starts again after a success');
});

test('a server that stays away is told after the second failure and until it answers', async t => {
  const page = await watched(t);
  page.hidden = true;
  await page.after(300000);
  await page.back();
  assert.equal(await page.answer('fail'), '');
  await page.after(8000);
  assert.match(await page.answer('fail'), /正在自动重试.*的内容/);
  await page.after(8000);
  assert.match(await page.answer('fail'), /正在自动重试/);
  await page.after(8000);
  assert.equal(await page.answer('ok'), '');
});

test('a read without an answer is told after ten seconds, and a failure at its end does not take that back', async t => {
  const page = await watched(t);
  await page.after(8000);
  assert.equal(await page.after(9999), '');
  assert.match(await page.after(1), /暂时连不上服务器/);
  assert.match(await page.after(20000), /暂时连不上服务器/);
  assert.match(await page.answer('fail'), /正在自动重试/);
  await page.after(8000);
  assert.equal(await page.answer('ok'), '');
});

test('a read cut off by leaving is asked again, not waited for', async t => {
  const page = await watched(t);
  await page.after(8000);
  page.hidden = true;
  await page.after(300000);
  const cut = page.reads.at(-1);
  assert.equal(await page.back(), '');
  assert.equal(cut.signal.aborted, true);
  assert.equal(page.reads.length, 3);
  assert.equal(await page.answer('ok'), '');
});

test('whoever waits for a read gets the answer to the one asked again', async t => {
  const page = await watched(t);
  const waiting = page.poller.refresh();
  page.hidden = true;
  await page.after(45000);
  await page.back();
  assert.equal(page.reads.length, 3);
  await page.answer('ok');
  assert.deepEqual(await waiting, { adopted: true, version: 2, ok: true, error: null });
  const asleep = page.poller.refresh();
  page.sleep(3600000);
  await page.after(10000);
  assert.equal(page.reads.length, 5);
  await page.answer('ok');
  assert.equal((await asleep).adopted, true);
});

test('timers that are always late neither hide an outage nor keep asking', async t => {
  const page = await watched(t);
  for (let i = 0; i < 4; i++) {
    await page.late(8000);
    await page.answer('fail');
  }
  assert.match(page.banner, /正在自动重试/);
  await page.after(8000);
  await page.answer('ok');
  assert.equal(page.banner, '');
  await page.after(8000);
  const asked = page.reads.length;
  for (let i = 0; i < 12; i++) await page.late(1000);
  assert.match(page.banner, /暂时连不上服务器/);
  assert.equal(page.reads.length, asked, 'the same read is waited for');
});

test('short naps while a read is out are no failure', async t => {
  const page = await watched(t);
  await page.after(8000);
  for (let i = 0; i < 4; i++) { page.sleep(20000); assert.equal(await page.after(1000), ''); }
  assert.equal(await page.answer('ok'), '');
});

test('a slow answer arrives although somebody comes back every few seconds', async t => {
  const page = await watched(t);
  const waiting = page.poller.refresh();
  for (let i = 0; i < 5; i++) { page.hidden = true; await page.after(3000); await page.back(); assert.equal(await page.after(3000), ''); }
  assert.deepEqual([page.reads.length, page.reads[1].signal.aborted], [2, false]);
  await page.answer('ok');
  assert.equal((await waiting).adopted, true);
});

test('somebody who keeps coming and going still gets the answer', async t => {
  const page = await watched(t);
  await page.after(8000);
  const waiting = page.poller.refresh();
  for (let i = 0; i < 12; i++) { page.hidden = true; await page.after(300); await page.back(); await page.after(300); }
  assert.equal(page.reads.length, 2);
  await page.answer('ok');
  await page.answer('ok');
  assert.equal((await waiting).adopted, true);
});

test('nothing is asked again under a dialog, and what was asked still counts from the return', async t => {
  const page = await watched(t);
  await page.after(8000);
  await page.after(6000);
  page.dialog = true;
  await page.back();
  assert.equal(page.reads.length, 2);
  assert.equal(page.reads[1].signal.aborted, false);
  assert.equal(await page.after(9000), '');
  assert.match(await page.after(1000), /暂时连不上服务器/);
});

test('a computer that slept with the page in sight is treated like coming back', async t => {
  const page = await watched(t);
  await page.after(8000);
  await page.answer('fail');
  page.sleep(3600000);
  assert.equal(await page.after(8000), '');
  assert.equal(await page.answer('fail'), '', 'the first failure after waking');
  await page.after(8000);
  page.sleep(3600000);
  const cut = page.reads.at(-1);
  assert.equal(await page.after(10000), '', 'a read from before the sleep is not slow');
  assert.equal(cut.signal.aborted, true);
  assert.equal(await page.answer('ok'), '');
  await page.after(8000);
  page.sleep(3600000);
  assert.equal(await page.answer('fail'), '');
  await page.after(8000);
  assert.match(await page.answer('fail'), /正在自动重试/);
});

test('a session change clears first and leaves only a one-shot generic reason, even with storage unavailable', t => {
  const order = [], handlers = {};
  const storage = new Map();
  globalThis.window = {
    addEventListener(key, fn) { handlers[key] = fn; },
    location: { reload: () => order.push('reload') },
    sessionStorage: {
      setItem(k, v) { storage.set(k, v); }, getItem: k => storage.get(k), removeItem: k => storage.delete(k),
    },
  };
  t.after(() => { delete globalThis.window; });
  watchSessionChanges(() => order.push('clear'));
  handlers.storage({ key: 'accts-session-change', newValue: 'ignore-me' });
  assert.deepEqual([...storage.values()], ['changed']);
  assert.match(consumeSessionChangeNotice(), /标签页/);
  assert.equal(consumeSessionChangeNotice(), '');
  handlers.pageshow({ persisted: true });
  assert.match(consumeSessionChangeNotice(), /历史/);
  delete window.sessionStorage;
  handlers.pageshow({ persisted: true });
  assert.equal(consumeSessionChangeNotice(), '');
  assert.deepEqual(order, ['clear', 'reload', 'clear', 'reload', 'clear', 'reload']);
});

test('late 401 from an aborted view cannot clear the next session', async t => {
  const gate = Promise.withResolvers();
  const controller = new AbortController();
  let cleared = false;
  setUnauthorizedHandler(() => { cleared = true; });
  t.after(() => setUnauthorizedHandler(null));
  t.mock.method(globalThis, 'fetch', () => gate.promise);
  const request = api.state({ signal: controller.signal });
  controller.abort();
  gate.resolve(Response.json({}, { status: 401 }));
  await assert.rejects(request, { status: 0 });
  assert.equal(cleared, false);
});

test('a stale snapshot is observable while polling is suspended, and a declined read is not adopted', async t => {
  t.mock.timers.enable({ apis: ['setTimeout'] });
  let accept = true;
  const poller = createStatePoller({ loadState: async () => ({}), canPoll: () => false,
    onSnapshot: () => accept, interval: () => 100, staleMs: 50 });
  poller.start();
  t.after(poller.stop);
  assert.ok((await poller.refresh()).adopted);
  t.mock.timers.tick(51);
  assert.equal(poller.status.stale, true);
  accept = false;
  const result = await poller.refresh();
  assert.ok(result.ok && !result.adopted && poller.status.stale);
});

test('an old 401 cannot sign out a new login even when the request has no signal', async t => {
  const slow = Promise.withResolvers();
  let clears = 0;
  setUnauthorizedHandler(() => clears++);
  t.after(() => setUnauthorizedHandler(null));
  t.mock.method(globalThis, 'fetch', path => {
    if (path === '/api/exclusive/auto-switch') return slow.promise;
    return Response.json({}, { status: path === '/api/auth/login' ? 200 : 401 });
  });
  const old = api.setExclusiveAutoSwitch(true);
  await assert.rejects(api.usageDevices({}), { status: 401 });
  assert.equal(clears, 1);
  await api.signIn({ username: 'second', password: 'password' });
  slow.resolve(Response.json({}, { status: 401 }));
  await assert.rejects(old, { status: 401 });
  assert.equal(clears, 1);
  await assert.rejects(api.state(), { status: 401 });
  assert.equal(clears, 2);
});

test('both exclusive writes follow the modal cancellation signal', async t => {
  const gate = Promise.withResolvers(), signals = [];
  const controller = new AbortController(), opts = { signal: controller.signal };
  t.mock.method(globalThis, 'fetch', (_, init) => {
    signals.push(init.signal);
    return gate.promise;
  });
  const requests = [api.setExclusiveAutoSwitch(true, 't', opts), api.setExclusiveCurrent('x', 'd', 't', opts)];
  controller.abort();
  gate.resolve(Response.json({}));
  await Promise.all(requests.map(p => assert.rejects(p, { status: 0 })));
  assert.ok(signals.every(s => s.aborted));
});
