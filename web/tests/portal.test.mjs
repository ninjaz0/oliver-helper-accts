import { test } from 'node:test';
import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import { api } from '../api.js';
import { createCliEnrollHelper } from '../devices.js';
import { validateGrantDraft } from '../grants.js';
import {
  usageScope, createReportLoader, usageSummaryHTML, deviceChip, batchResult,
  checkTenantUsage, downloadHTML, submitGrant, eligibleAccounts, eligibility, syncBudgets,
} from '../portal.js';

const exclusive = { id: 'e', userKind: 'exclusive' };
const platform = { role: 'platform', tenantId: 'self' };
const scope = usageScope(1, platform, exclusive);
const now = Date.parse('2026-12-21T15:59:59.999Z');

test('exclusive customer and explicit platform preview both have a report without a pool', async t => {
  assert.ok(usageScope(0, { role: 'tenant', tenantId: 'e' }, exclusive));
  assert.equal(usageScope(0, { role: 'tenant', tenantId: 'other' }, exclusive), null);
  assert.equal(usageScope(0, platform, null), null);
  assert.notEqual(scope.key, usageScope(2, platform, exclusive).key);
  const calls = [];
  t.mock.method(globalThis, 'fetch', async url => {
    calls.push(new URL(url, 'https://test.invalid'));
    return Response.json({ by: 'account', summary: {}, daily: [], breakdown: [{ label: '已移除账号 #123' }] });
  });
  let adopted;
  await createReportLoader().load(scope, 7, 'account', now, (data, buckets) => {
    adopted = { data, buckets };
  }, assert.fail);
  assert.equal(calls.length, 1);
  const [url] = calls;
  assert.equal(url.pathname, '/api/usage/report');
  for (const [k, v] of Object.entries({ tenantId: 'e', view: 'customer', by: 'account',
    granularity: 'day', tz: 'Asia/Shanghai', includeEstimated: '1', to: String(now + 1) })) {
    assert.equal(url.searchParams.get(k), v);
  }
  assert.equal(adopted.buckets.length, 7);
  assert.equal(adopted.buckets.at(-1), '2026-12-21');
  assert.equal(adopted.data.breakdown[0].label, '已移除账号 #123');
});

test('late success, failure and A → B → A cannot replace the latest atomic report', async () => {
  const calls = [], adopted = [];
  const loader = createReportLoader((params, opts) => {
    const gate = Promise.withResolvers();
    calls.push({ ...gate, ...opts });
    return gate.promise;
  });
  const load = (days, who = scope) => loader.load(who, days, 'device', now, data => adopted.push(data.id), assert.fail);
  const report = id => ({ id, by: 'device', daily: [], summary: {}, breakdown: [] });
  const pending = [load(7), load(90), load(30, usageScope(1, platform, { id: 'b' })), load(30)];
  assert.deepEqual(calls.map(c => c.signal.aborted), [true, true, true, false]);
  calls[3].resolve(report('latest'));
  calls[1].resolve(report('90d'));
  calls[0].reject(new Error('late'));
  calls[2].resolve(report('wrong tenant'));
  await Promise.all(pending);
  const loggingOut = load(30);
  loader.abort();
  calls[4].resolve(report('old session'));
  await loggingOut;
  assert.deepEqual(adopted, ['latest']);
});

test('summary preserves exact requests, all three input types and separately estimated usage', () => {
  const html = usageSummaryHTML({ summary: { formal: { input: 90, cachedInput: 20, cacheWrite: 12,
    eventCount: 123456789, output: 10 }, estimated: { input: 50 } } });
  assert.match(html, /非缓存 58 · 缓存读取 20 · 缓存写入 12/);
  assert.match(html, /123,456,789/);
  assert.match(html, /估算另列 · 50/);
});

test('an unavailable usage store never reads as zero usage or as paused', () => {
  const html = usageSummaryHTML({ summary: { formal: {}, estimated: {} }, enabled: false, available: false });
  assert.match(html, /暂不可用/);
  assert.doesNotMatch(html, /quota-card|暂停统计|>0</);
});

test('revocation overrides a retained active report and same-name devices are distinct', () => {
  const d = { id: 'dev-000001', name: 'Mac', hostname: 'hostA', status: 'revoked' };
  const devices = [d, { ...d, id: 'dev-000002', hostname: 'hostB' }];
  const html = deviceChip(d, devices, { collectionState: 'active', statusReportedAt: new Date(now).toISOString() });
  assert.match(html, /hostA.*dev-000001/);
  assert.match(html, /已吊销/);
  assert.doesNotMatch(html, /采集中|badge--success|时间未知/);
  assert.match(deviceChip({ ...d, status: 'active' }, devices), /暂无记录/);
});

test('release cards bind the filename and leave out technical details', () => {
  const dmg = { filename: 'Mac-1.dmg', size: 1024, sha256: 'a'.repeat(64) };
  const arm64 = { filename: 'Win-1.zip', size: 2048, sha256: 'b'.repeat(64) };
  const html = downloadHTML({ version: '1', dmg, windows: { arm64 }, notes: '<script>' },
    'Windows ARM64');
  assert.match(html, /href="\/downloads\/Win-1.zip"[^]*href="\/downloads\/Mac-1.dmg"/);
  assert.doesNotMatch(html, /SHA-256|[ab]{64}|登录站点|增量/);
  assert.doesNotMatch(html, /latest.dmg|增量更新|<script>/);
  // One system is shown at a time, the visitor's own first.
  assert.match(html, /data-dl-target="0" aria-label="Windows ARM64" >[^]*data-dl-target="1" aria-label="macOS" hidden>/);
  assert.match(html, /aria-pressed="true">Windows ARM64<[^]*aria-pressed="false">macOS</);
  assert.match(downloadHTML(null, ''), /暂无可验证的安装包/);
});

test('CLI enrollment stays collapsed and sends nothing until explicit generation', async t => {
  const html = await readFile(new URL('../index.html', import.meta.url), 'utf8');
  assert.match(html, /id="cli-root"/);
  const calls = [];
  t.mock.method(api, 'createRegistrationCode', async body => {
    calls.push(body);
    return { code: 'sample', expiresAt: new Date(now + 600000).toISOString(), agentCommand: '' };
  });
  const helper = createCliEnrollHelper({ clock: { now: () => now } });
  assert.match(helper.render(), /aria-expanded="false"/);
  helper.setTenant('e');
  helper.toggle();
  assert.equal(calls.length, 0);
  await helper.generate();
  try {
    assert.deepEqual(calls, [{ tenantId: 'e' }]);
    assert.match(helper.render(), /600.*秒[^]*sample[^]*disabled>复制命令/);
    helper.setTenant('b');
    assert.doesNotMatch(helper.render(), /sample/);
  } finally { helper.reset(); }
});

test('custom minutes cannot fall back, valid grant writes run inside the modal lock', async t => {
  const fields = { accountId: 'a', deviceId: 'd', followPoolExpiry: false,
    accounts: [{ id: 'a', mode: 'idle', refreshOwner: 'server', dispatchMode: 'share' }],
    devices: [{ id: 'd', status: 'active' }], eligibility: { a: { canGrant: true } } };
  let locked = false;
  const controller = { async runPending(fn, { payload }) {
    locked = true;
    try { return await fn(payload, { signal: AbortSignal.timeout(1000) }); }
    finally { locked = false; }
  } };
  const calls = [];
  t.mock.method(api, 'createGrant', async payload => { assert.ok(locked); calls.push(payload); });
  for (const minutes of ['', '1.5', '0', '43201', 'abc', '12']) {
    await submitGrant(controller, validateGrantDraft({ ...fields, minutes }));
  }
  assert.deepEqual(calls, [{ accountId: 'a', deviceId: 'd', kind: 'share', minutes: 12, followPoolExpiry: false }]);
});

test('quota check has a required tenant, never a global fallback, and all failures warn', async t => {
  const calls = [];
  t.mock.method(globalThis, 'fetch', async (url, opts) => {
    calls.push([url, opts.method, JSON.parse(opts.body)]);
    return Response.json({ checked: 0, failed: 3, skipped: 1 });
  });
  assert.throws(() => checkTenantUsage(''));
  const result = batchResult(await checkTenantUsage('a/b'));
  assert.deepEqual(calls, [['/api/portal/check-usage?tenantId=a%2Fb', 'POST', { force: true }]]);
  assert.ok(result.warning);
  assert.match(result.message, /全部失败.*成功 0.*失败 3.*跳过 1/);
  assert.match(batchResult({ checked: 2, failed: 1 }).message, /部分失败/);
});

test('crossing an account budget deadline blocks only that account while rechecking', () => {
  const ctx = { tenant: { id: 'e' }, clock: { now: () => now },
    accounts: ['a', 'b'].map(id => ({ id, dispatchMode: 'share' })) };
  const rules = { a: { canGrant: true }, b: { canGrant: false, canSwapOut: true } };
  const expired = { tenantId: 'e', scope: 'account', visibleAccountId: 'a', resetAt: Math.floor(now / 1000), state: 'enforce' };
  const gated = eligibleAccounts(ctx, rules, [expired]);
  assert.equal(gated.a.canGrant, false);
  assert.equal(gated.b.canSwapOut, true);
  assert.equal(rules.a.canGrant, true);
  assert.equal(eligibleAccounts(ctx, rules, [{ ...expired, state: 'observe' }]), rules);
});

test('grant and swap permissions wait for both responses and obey known stops in either order', async t => {
  const clock = { now: () => now };
  const ctx = { tenant: { id: 't' }, clock, pools: [{ poolId: 'p', poolName: 'pool' }],
    accounts: ['a', 'b'].map(id => ({ id, poolIds: ['p'], dispatchMode: 'share' })) };
  const allow = { canGrant: true, canSwapOut: true };
  let s;
  const rule = { tenantId: 't', state: 'enforce', scope: 'account', visibleAccountId: 'a', status: 'exhausted', limit: 0 };
  let budget, rules;
  t.mock.method(api, 'budgets', () => budget.promise);
  t.mock.method(api, 'getBudgetEligibility', () => rules.promise);
  for (const pool of [false, true]) {
    for (const rulesFirst of [false, true]) {
      s = { tenantId: 't', controller: new AbortController() };
      budget = Promise.withResolvers();
      rules = Promise.withResolvers();
      const running = syncBudgets(s, clock, () => {});
      const stop = pool ? { ...rule, scope: 'pool', managed: true, limit: 5 } : rule;
      const read = () => eligibility(s, ctx);
      const answer = () => rules.resolve({ tenantId: 't', eligibility: { a: allow, b: allow } });
      if (rulesFirst) { answer(); await rules.promise; }
      assert.ok(!read().a?.canGrant && !read().a?.canSwapOut && !read().b?.canGrant);
      budget.resolve({ budgets: [stop] });
      await budget.promise;
      if (!rulesFirst) {
        assert.ok(!read().a.canGrant && !read().a.canSwapOut && !read().b?.canGrant);
        assert.match(read().a.reason, pool ? /用尽/ : /暂停/);
        answer();
      }
      await running;
      assert.equal(read().a.canGrant, false);
      assert.equal(read().a.canSwapOut, !pool);
      assert.equal(read().b.canGrant, !pool);
    }
  }
  // A later poll that loses permissions applies the loss before budgets arrive.
  s = { tenantId: 't', controller: new AbortController(), eligibleUntil: now + 60000, eligibility: { a: allow, b: allow, c: allow } };
  budget = Promise.withResolvers();
  rules = Promise.withResolvers();
  let redraws = 0;
  const losing = syncBudgets(s, clock, () => redraws++);
  rules.resolve({ tenantId: 't', eligibility: { a: { canGrant: false, canSwapOut: true, reason: '已用尽' }, b: allow, d: allow } });
  await new Promise(resolve => setImmediate(resolve));
  assert.equal(redraws, 1);
  assert.deepEqual([eligibility(s, ctx).a.canGrant, eligibility(s, ctx).a.canSwapOut, eligibility(s, ctx).a.reason], [false, true, '已用尽']);
  assert.ok(eligibility(s, ctx).b.canGrant);
  assert.equal(eligibility(s, ctx).c, undefined);
  assert.equal(eligibility(s, ctx).d, undefined, 'a new permission waits for the complete pair');
  budget.resolve({ budgets: [] });
  await losing;
  assert.ok(eligibility(s, ctx).d.canGrant);
  // A later poll keeps the previous answer, except for a stop it reports.
  s = { tenantId: 't', controller: new AbortController(), eligibleUntil: now + 60000, eligibility: { a: allow, b: allow } };
  budget = Promise.withResolvers();
  rules = Promise.withResolvers();
  const polling = syncBudgets(s, clock, () => {});
  assert.ok(eligibility(s, ctx).a.canGrant && eligibility(s, ctx).b.canGrant);
  budget.resolve({ budgets: [rule] });
  await budget.promise;
  assert.ok(!eligibility(s, ctx).a.canGrant && eligibility(s, ctx).b.canGrant);
  assert.deepEqual(eligibility(s, { ...ctx, clock: { now: () => now + 60001 } }).b, undefined);
  rules.resolve({ tenantId: 't', eligibility: { a: allow, b: allow } });
  await polling;
  budget = Promise.withResolvers();
  rules = Promise.withResolvers();
  const failed = syncBudgets(s, clock, () => {});
  budget.reject(Error('503'));
  rules.resolve({ tenantId: 't', eligibility: { a: allow } });
  await failed;
  assert.ok(!eligibility(s, ctx).a.canSwapOut);
});

test('the sign-in page has no small print and does not point to the sign-in with the admin key', async () => {
  const page = name => readFile(new URL('../' + name, import.meta.url), 'utf8');
  assert.doesNotMatch(await page('index.html'), /管理密钥|自动统计本机/);
  assert.match(await page('admin/index.html'), /管理密钥/);
});
