import assert from 'node:assert/strict';
import { test } from 'node:test';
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
    stale: true, consecutiveFailures: 2, lastError: failure });
  failure = null;
  await poller.refresh();
  assert.equal(changes.length, 4);
  assert.ok(!poller.status.stale && !poller.status.offline && !poller.status.lastError);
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
    onSnapshot: () => accept, intervalMs: 100, staleMs: 50 });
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
