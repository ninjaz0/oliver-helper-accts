import assert from 'node:assert/strict';
import { test } from 'node:test';
import { api } from '../api.js';
import { basisPoints, budgetPayload, calibrationSummary, sourceSummary } from '../admin/budgets.js';
import { createWarningHistory, budgetTime, budgetWarnings, managedStopReason, renderBudget, renderPortalBudgets, ruleLabel } from '../budgets.js';
import { renderQuotaHistorySVG, renderQuotaMini } from '../format.js';

const fixed = {
  tenantId: 't1', scope: 'pool', targetId: 'p1', state: 'enforce', mode: 'tokens',
  period: 'week', tokens: '1000000', percent: '', plan: '', extra: '0', reason: '',
};
const row = {
  ...budgetPayload(fixed), id: 'r1', version: 4, name: 'internal pool',
  used: 600000, limit: 1000000, remaining: 400000, status: 'ok', resetAt: 1797782400,
};
const context = {
  tenant: { id: 't1' },
  pools: [{ poolId: 'p1', poolName: '研发池' }],
  accounts: [{ id: 'a1', email: 'current@example.test', label: 'private note' }],
};

test('percentage is represented exactly at basis-point precision and can exceed one plan', () => {
  assert.equal(basisPoints('0'), 0);
  assert.equal(basisPoints(' 1.09 '), 109);
  assert.equal(basisPoints('123.4'), 12340);
  assert.equal(basisPoints('10000.00'), 1_000_000);
  for (const bad of ['', ' ', '-1', '10000.01', '1.001', '1e3', 'NaN', 'Infinity']) {
    assert.throws(() => basisPoints(bad));
  }
  for (const [plan, multiple] of [['plus', 0.25], ['pro100', 2.5], ['pro200', 5], ['pro500', 12.5]]) {
    const request = budgetPayload({ ...fixed, mode: 'plan', plan, period: 'once', percent: '25' });
    assert.equal(request.tokens, 0);
    assert.equal(request.period, 'week');
    assert.equal(request.basisPoints, 2500);
    assert.ok(ruleLabel({ ...request, source: 'local' }).includes(`${multiple} 份 Plus`));
  }
});

test('budget request validates integers and sends only writable fields plus the current revision', () => {
  const payload = budgetPayload({ ...fixed, tokens: '0', extra: '123', reason: ' 补额 ', used: 99, limit: 120 }, row);
  assert.deepEqual(payload, {
    tenantId: 't1', targetId: 'p1', scope: 'pool', mode: 'tokens', state: 'enforce', plan: '',
    period: 'week', tokens: 0, basisPoints: 0, version: 4, extra: 123, reason: '补额',
  });
  for (const invalid of ['', '-1', '1.5', '10e6', '1000000000000001']) {
    assert.throws(() => budgetPayload({ ...fixed, tokens: invalid }));
  }
  assert.throws(() => budgetPayload({ ...fixed, extra: '10' }, row), /变更原因/);
  assert.throws(() => budgetPayload(fixed, { ...row, extra: 100 }), /变更原因/);
  assert.throws(() => budgetPayload(fixed, { ...row, status: 'frozen' }), /重新核准/);
  assert.throws(() => budgetPayload({ ...fixed, reason: '字'.repeat(201) }), /200/);
  for (const period of ['once', 'day', 'week', 'month']) {
    assert.equal(budgetPayload({ ...fixed, period }).period, period);
  }
});

test('Plus calibration makes training scope, validation error and missing weights visible', () => {
  const sample = {
    version: '2026-12-21', ready: true, samples: 4, accounts: 2, validationSamples: 1, error: 0.13,
    capacity: 1_000_000, minCapacity: 900_000, maxCapacity: 1_200_000,
    fromAt: 1797582500, toAt: 1797782400,
    weights: [{ model: '<test>', serviceTier: 'standard', input: 1_000_000, output: 5_000_000, cached: 50_000, cacheWrite: 0 }],
  };
  const html = calibrationSummary(sample);
  assert.match(html, /可发布/);
  assert.match(html, /验证误差 13.0%/);
  assert.match(html, /900,000 至 1,200,000/);
  assert.match(html, /&lt;test&gt;/);
  assert.match(html, /净输入 1 · 缓存读 0.05 · 缓存写 待测 · 输出 5/);
  assert.doesNotMatch(calibrationSummary({ ...sample, ready: false }), /可发布/);
});

test('portal keeps the personal balance across replacements and hides other tenants and admin labels', () => {
  const res = { budgets: [row, { ...row, tenantId: 't2', used: 987654 },
    { ...row, scope: 'account', targetId: 'a1', name: 'private account' },
    { ...row, state: 'off', used: 543219 }] };
  const html = renderPortalBudgets(res, context);
  assert.match(html, /研发池/);
  assert.match(html, /剩余 400,000 Token/);
  assert.match(html, /current@example.test/);
  assert.doesNotMatch(html, /internal pool|private|987,654|543,219|data-budget-edit/);
  const replaced = renderPortalBudgets(res, { ...context, accounts: [{ id: 'a2', email: 'next@example.test' }] });
  assert.match(replaced, /剩余 400,000 Token/);
  assert.doesNotMatch(replaced, /current@example.test|next@example.test|private/);
  assert.equal(renderPortalBudgets({ budgets: [row] }, { tenant: { id: 't2' } }), '');
});

test('redacted tenant budgets keep public pool names and alert only once per threshold and period', () => {
  const seen = new Map();
  const masked = { ...row, targetId: '', name: '研发池', warning: 80 };
  const res = { budgets: [masked, { ...masked, id: 'r2', tenantId: 't2' }] };
  assert.match(renderPortalBudgets(res, context), /研发池/);
  assert.match(budgetWarnings(res, context, seen)[0], /研发池.*80%/);
  assert.deepEqual(budgetWarnings(res, context, seen), []);
  masked.warning = 95;
  assert.match(budgetWarnings(res, context, seen)[0], /95%/);
  masked.warning = 80;
  assert.deepEqual(budgetWarnings(res, context, seen), []);
  masked.resetAt += 604800;
  assert.equal(budgetWarnings(res, context, seen).length, 1);
  masked.state = 'observe';
  masked.warning = 100;
  assert.deepEqual(budgetWarnings(res, context, seen), []);
});

test('budget display separates pool wait, exhaustion, observation, pending, and scheduled changes', () => {
  const wait = renderBudget({ ...row, status: 'waiting' });
  assert.match(wait, /等待可用账号/);
  assert.match(wait, /剩余 400,000/);
  const exhausted = { ...row, status: 'exhausted', used: 1001000, remaining: 0, warning: 100 };
  assert.match(renderBudget(exhausted), /超出 1,000/);
  assert.match(renderBudget({ ...exhausted, state: 'observe' }), /已达观察上限/);
  assert.doesNotMatch(renderBudget({ ...exhausted, state: 'observe' }), /已停止发放/);
  for (const status of ['pending', 'stale', 'frozen']) {
    assert.doesNotMatch(renderBudget({ ...row, status, remaining: 0 }), /剩余 0/);
  }
  const html = renderBudget({ ...row, name: '<img>', warning: 95, next: { mode: 'plan', plan: 'pro100', basisPoints: 2500 } });
  assert.match(html, /&lt;img&gt;/);
  assert.match(html, /已达 95%/);
  assert.match(html, /下期生效.*Pro 100 × 25%（按下期基准）/);
  assert.doesNotMatch(html, /份 Plus/);
  const pending = renderBudget({ ...row, mode: 'plan', plan: 'pro100', basisPoints: 2500, status: 'pending' });
  assert.match(pending, /套餐周基准待核对/);
  assert.doesNotMatch(pending, /份 Plus|平台估算/);
  assert.match(budgetTime(Date.parse('2026-12-20T16:00:00Z') / 1000), /12.21 00:00/);
});

test('managed pool waiting and stops are scoped; device diagnostics stay in the console', () => {
  const waiting = { ...row, status: 'waiting', managed: true, waitMessage: '窗口耗尽',
    nextCheckAt: 1797782400, pendingCleanup: 3, cleanupConflicts: 2, incompatibleDevices: 1 };
  const res = { budgets: [waiting] };
  const admin = renderBudget(waiting, { edit: true });
  assert.match(admin, /3 台待确认清理/);
  assert.match(admin, /2 台清理冲突/);
  assert.match(admin, /1 台在线设备需更新/);
  const html = renderPortalBudgets(res, context);
  assert.match(html, /窗口耗尽.*下次复核/);
  assert.doesNotMatch(html, /待确认清理|清理冲突|需更新/);
  assert.equal(managedStopReason(res, context), '等待可用账号');
  waiting.status = 'exhausted';
  assert.equal(managedStopReason(res, context), '个人额度已用尽');
  waiting.state = 'observe';
  assert.equal(managedStopReason(res, context), '');
  assert.equal(managedStopReason(res, { tenant: { id: 't2' } }), '');
});

test('actual window duration and presence determine the mini meter and history', () => {
  const weekly = renderQuotaMini({
    primaryWindowSeconds: 604800, primaryUsedPercent: 63, secondaryUsedPercent: 0,
  });
  assert.match(weekly, /7d/);
  assert.match(weekly, /63%/);
  assert.doesNotMatch(weekly, /5h|>0%/);
  const zero = renderQuotaMini({
    primaryUsedPercent: 0, primaryWindowSeconds: 604800,
    secondaryWindowSeconds: 18000, secondaryUsedPercent: 0, hasSecondaryWindow: true,
  });
  assert.match(zero, /5h/);
  assert.match(zero, />0%/);
  assert.doesNotMatch(zero, /7d/);
  assert.doesNotMatch(renderQuotaMini({}), /progress/);
  const history = renderQuotaHistorySVG([{ hourUtc: 1797782400, primaryWindowSeconds: 604800, primaryPercent: 63 }]);
  assert.match(history, /7d/);
  assert.doesNotMatch(history, /次窗口/);
});

test('requests use the session client, scoped URLs, and strict preview and publish bodies', async (t) => {
  const calls = [];
  t.mock.method(globalThis, 'fetch', async (url, opts) => {
    calls.push([url, opts.method, opts.credentials, opts.body && JSON.parse(opts.body)]);
    return Response.json({});
  });
  const input = { ...budgetPayload(fixed), preview: true };
  const publish = { accountIds: ['plus1'], publish: true, version: 'v1' };
  await api.budgets('t&one');
  await api.budgets('');
  await api.saveBudget(input);
  await api.calibrateBudget(publish);
  assert.deepEqual(calls, [
    ['/api/budgets?tenantId=t%26one', 'GET', 'same-origin', undefined],
    ['/api/budgets', 'GET', 'same-origin', undefined],
    ['/api/admin/budgets', 'POST', 'same-origin', input],
    ['/api/admin/budgets/calibrate', 'POST', 'same-origin', publish],
  ]);
});

test('Radar budgets use the published tier directly and display API-equivalent amounts', () => {
  const b = { ...row, mode: 'plan', plan: 'pro100', basisPoints: 2500, source: 'codexradar',
    limit: 263250000, used: 12500000, remaining: 250750000, sourceAt: 1797835553 };
  const html = renderBudget(b);
  assert.match(html, /Pro 100 × 25% · CodexRadar/);
  assert.match(html, /剩余 US\$250.75 API 等值/);
  assert.doesNotMatch(html, /份 Plus|加权单位|263,250,000/);
  const data = sourceSummary([{ plan: 'pro100', source: 'codexradar', reason: 'deviation',
    radar: { microUsd: 1053000000, samples: 39, priceVersion: 19, updatedAt: 1797835553 },
    localMicroUsd: 800000000 }]);
  assert.match(data, /偏差超过 15%/);
  assert.match(data, /1,053.00/);
  assert.match(data, /39 台设备/);
  assert.match(data, /价表 v19/);
  const changed = { ...fixed, mode: 'plan', plan: 'pro100', percent: '25', extra: '2.500001', reason: '测试' };
  assert.equal(budgetPayload(changed, b).extra, 2500001);
  assert.throws(() => budgetPayload({ ...changed, extra: '0.0000001' }, b), /六位/);
});

test('temporary review of a pending weekly plan is an explicit admin operation', () => {
  const b = { ...row, mode: 'plan', plan: 'pro200', basisPoints: 5000, status: 'pending' };
  assert.match(renderBudget(b, { edit: true }), /核准本周剩余 Token/);
  assert.doesNotMatch(renderBudget(b), /data-review-remaining/);
  for (const status of ['ok', 'exhausted', 'frozen', 'stale']) {
    assert.doesNotMatch(renderBudget({ ...b, status }, { edit: true }), /data-review-remaining/);
  }
  assert.doesNotMatch(renderBudget({ ...b, state: 'observe' }, { edit: true }), /data-review-remaining/);
});

test('visible account IDs resolve only inside the current customer projection', () => {
  const b = { ...row, scope: 'account', visibleAccountId: 'a1', targetId: '', name: 'private' };
  const ctx = { ...context, accounts: [...context.accounts, { id: 'a2', email: 'second@example.test' }] };
  const html = renderPortalBudgets({ budgets: [b, { ...b, id: 'r2', visibleAccountId: 'a2' }] }, ctx);
  assert.match(html, /current@example.test[^]*second@example.test/);
  const hidden = renderPortalBudgets({ budgets: [{ ...b, visibleAccountId: 'unknown', targetId: 'a1' }] }, ctx);
  assert.doesNotMatch(hidden, /@example|private|unknown/);
});

test('exhaustion events repeat after replenishment but lower thresholds stay deduplicated', () => {
  const seen = new Map();
  const b = { ...row, resetAt: 0, period: 'once', warning: 95, exhaustionSeq: 1 };
  const messages = () => budgetWarnings({ budgets: [b] }, context, seen);
  assert.match(messages()[0], /95%/);
  Object.assign(b, { status: 'exhausted', warning: 100, limit: 0 });
  assert.match(messages()[0], /已暂停/);
  assert.deepEqual(messages(), []);
  Object.assign(b, { status: 'ok', warning: 80, limit: 1000 });
  assert.deepEqual(messages(), []);
  Object.assign(b, { status: 'exhausted', warning: 100, exhaustionSeq: 2 });
  assert.match(messages()[0], /已用尽/);
  assert.deepEqual(messages(), []);
});

test('budget reset uncertainty hides previous balances and next checks show seconds', () => {
  const b = { ...row, startMs: (row.resetAt - 86400) * 1000, extra: 1, extraExpiresAt: row.resetAt };
  const clock = { now: () => row.resetAt * 1000 - 5, inBand: () => true };
  const html = renderPortalBudgets({ budgets: [b] }, { ...context, clock });
  assert.match(html, /起算/);
  assert.doesNotMatch(html, /补额截止/);
  assert.match(html, /待.*核对/);
  assert.doesNotMatch(html, /400,000/);
  const pending = renderBudget({ ...row, status: 'pending', unknownReason: 'incomplete_usage', nextCheckAt: row.resetAt + 15 });
  assert.match(pending, /记录不完整/);
  assert.match(pending, /预计复核.*:15/);
});

test('expired plans and adjustments disappear at reset, including during an outage', () => {
  const rule = { ...row, next: { mode: 'plan', plan: 'pro100', basisPoints: 10000 }, extra: 7 };
  const render = ms => renderPortalBudgets({ budgets: [rule] }, { ...context, clock: { now: () => ms } });
  assert.match(render(row.resetAt * 1000 - 1), /下期生效[^]*本期补额/);
  const html = render(row.resetAt * 1000);
  assert.match(html, /新周期待核对/);
  assert.doesNotMatch(html, /执行中|下期生效|Pro 100|本期补额|含补额|400,000/);
});

test('billing problems distinguish missing prices, weights, incomplete windows and legacy data', () => {
  for (const [unknownReason, message] of [
    ['missing_price', /缺少模型价格.*管理员核准/], ['missing_weight', /缺少模型权重.*管理员核准/],
    ['incomplete_window', /记录暂不完整.*重试/], ['unknown', /原因未知/],
    ['erased', /记录已清除/], ['overflow', /超出范围/],
  ]) assert.match(renderBudget({ ...row, status: 'pending', unknownReason }), message);
});

test('exhaustion history survives reload, resets on login or logout and tolerates blocked storage', t => {
  const storage = new Map();
  globalThis.window = { sessionStorage: {
    getItem: k => storage.get(k), setItem: (k, v) => storage.set(k, v), removeItem: k => storage.delete(k),
  } };
  t.after(() => { delete globalThis.window; });
  const b = { ...row, status: 'exhausted', warning: 100, exhaustionSeq: 1 };
  let history = createWarningHistory();
  const count = key => history.warnings(key, { budgets: [b] }, context).length;
  assert.equal(count('login-a'), 1);
  history = createWarningHistory();
  assert.equal(count('login-a'), 0);
  b.exhaustionSeq++;
  assert.equal(count('login-a'), 1);
  history = createWarningHistory();
  assert.equal(count('login-a'), 0);
  assert.equal(count('login-b'), 1);
  history.clear();
  assert.equal(storage.size, 0);
  Object.defineProperty(window, 'sessionStorage', { get() { throw Error('disabled'); } });
  assert.equal(count('login-c'), 1);
  assert.equal(count('login-c'), 0);
});

test('review basis distinguishes missing weight by model, tier and count', async () => {
  const { reviewBasis, radarFailure } = await import('../admin/budgets.js');
  const html = reviewBasis({ version: 9, used: 34, unknownReason: 'missing_weight',
    unmetered: [{ model: '<model>', serviceTier: 'fast', tokens: 1234, reason: 'missing_weight' }] });
  assert.match(html, /版本 9.*缺少权重.*已计量 34/);
  assert.match(html, /&lt;model&gt; · fast · 1,234 Token/);
  const conflict = { code: 'price_version_conflict', details: { required: 4, public: 6 } };
  assert.match(radarFailure(conflict), /v4.*v6.*暂无缓存/);
  assert.match(radarFailure(conflict, [{ radar: {} }]), /v4.*v6.*已保留/);
});

test('calibration lists both qualifying and excluded accounts', () => {
  const html = calibrationSummary({ samples: 2 }, false,
    [{ accountId: 'a', samples: 2 }, { accountId: 'b', samples: 0, reason: '采集缺口' }], [{ id: 'a', label: '<test>' }]);
  assert.match(html, /&lt;test&gt; · a · 2 个合格周样本/);
  assert.match(html, /b · 0 个合格周样本 · 采集缺口/);
});
