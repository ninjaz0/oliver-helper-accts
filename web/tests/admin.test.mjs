import assert from 'node:assert/strict';
import { test } from 'node:test';
import { readFile } from 'node:fs/promises';
import { api } from '../api.js';
import { validateGrantDraft, interpretDeliveryOutcome } from '../grants.js';
import { hasBaseline } from '../admin/budgets.js';

// Load the real event handlers without a browser dependency or a live session.
const elements = new Map();
class Element extends EventTarget {
  dataset = {};
  classList = { add() {}, toggle() {}, remove() {} };
  isConnected = true;
  setAttribute() {}
  insertBefore() {}
  querySelectorAll() { return []; }
  getBoundingClientRect() { return { top: 90 }; }
  focus(options) { this.options = options; document.activeElement = this; }
  setSelectionRange(...args) { this.selection = args; }
  replaceChildren() {}
}
const get = key => {
  if (!elements.has(key)) elements.set(key, Object.assign(new Element(), { ownerDocument: document }));
  return elements.get(key);
};
globalThis.document = Object.assign(new Element(), { querySelector: get, createElement: () => new Element(), body: new Element() });
globalThis.window = Object.assign(new Element(), { matchMedia: () => new Element(), scrollY: 900,
  scrollTo(x, y) { this.scrollY = y; } });
const state = api.state;
// The poller captures this function on import. Later refreshes use each test's fixture.
api.state = function initialRead(opts) {
  return api.state === initialRead ? new Promise(() => {}) : api.state(opts);
};
const { matchesSearch, sortByExpiry, adminAlerts, describeImpact, pageQuery, reportChanges, preserveView, renderSwapRequests, historyFilters, movePage, markPendingRows, runRow, nextGrantExpiry, renderGrants, poolOccupancy, poolProblems, auditQuery, swapTargetField } = await import('../admin/app.js');
api.state = state;

test('poll restores the same entity/action, horizontal scroll, viewport and selection', () => {
  const ws = get('#workspace');
  const old = Object.assign(new Element(), { dataset: { error: 'r2' }, selectionStart: 1, selectionEnd: 3, selectionDirection: 'backward' });
  const other = Object.assign(new Element(), { dataset: { error: 'r1' } });
  const next = Object.assign(new Element(), { dataset: { error: 'r2' } });
  let table = { scrollLeft: 283, scrollTop: 30 };
  ws.contains = el => el === old;
  ws.querySelectorAll = selector => selector.startsWith('.table') ? [table] : [other, next];
  document.activeElement = old;
  preserveView(() => {
    table = {};
    old.isConnected = false;
    document.activeElement = document.body;
  });
  assert.equal(document.activeElement, next);
  assert.equal(next.options.preventScroll, true);
  assert.deepEqual(next.selection, [1, 3, 'backward']);
  assert.equal(table.scrollLeft, 283);
  assert.equal(table.scrollTop, 30);
  assert.equal(window.scrollY, 900);
});

test('pool impact requires a digest and enforces the delete barrier', () => {
  const impact = { action: 'delete', version: 4, impactDigest: 'd', bindings: [], removedAccountIds: [], active: [{ id: 'g' }], standby: [],
    shortened: [], lease: [], enforceRules: [{ id: 'b', tenantId: 'tenant' }] };
  const review = describeImpact(impact);
  assert.ok(review.blocked);
  assert.match(review.text, /使用中 1 项/);
  assert.match(review.text, /tenant \/ b/);
  assert.equal(describeImpact({ ...impact, enforceRules: [] }).blocked, false);
  assert.throws(() => describeImpact({ ...impact, impactDigest: '' }), /预演/);
});

test('alerts deduplicate overlapping reasons by scope and identifier', () => {
  const alerts = adminAlerts({ accounts: [{ id: '1', mode: 'lease_lost', healthStatus: 'banned' },
    { id: '2', healthStatus: 'auth_invalid' }], exclusiveAccounts: [{ id: '1', status: 'needs_relogin' }] });
  assert.deepEqual([...alerts.keys()], ['pool:1', 'pool:2', 'exclusive:1']);
});

test('approval lists every account and only usable ones can be chosen', () => {
  const html = swapTargetField([{ accountId: 'acc-1', label: '同名', eligible: true }, { accountId: 'acc-2', label: '同名', eligible: false, reason: '<过期>' }]);
  assert.match(html, /1 个可用/);
  assert.match(html, /<option value="acc-1">同名 · acc-1/);
  assert.match(html, /<option disabled>同名 · acc-2 · &lt;过期&gt;/);
  assert.match(swapTargetField([{ accountId: 'a', label: 'A', reason: 'x' }]), /disabled>\s*<option value="">没有可用账号/);
});

test('A/B health and duration restrictions, committed preparation failure warns against repeat', () => {
  for (const kind of ['share', 'lease']) for (const healthStatus of ['banned', 'auth_invalid']) {
    const draft = validateGrantDraft({ kind, accountId: 'a', accounts: [{ id: 'a', dispatchMode: kind, healthStatus }], minutes: '' });
    assert.ok(draft.accountOptions[0].disabled && draft.errors.minutes);
    assert.equal(draft.payload, null);
  }
  assert.match(interpretDeliveryOutcome({ deliveryState: 'prep_failed' }).message, /已落库.*勿重复/);
});

test('history query preserves filters and offset, report patches omit untouched fields after a conflict', () => {
  assert.deepEqual(pageQuery({ q: ' word ', kind: 'manual', tenantId: 't', status: 'new', offset: 50 }),
    { q: 'word', tenantId: 't', status: 'new', kind: 'manual', offset: 50, limit: 50 });
  for (const version of [1, 2]) {
    const base = { status: version === 1 ? 'new' : 'triaged', version, adminNote: 'other' };
    assert.deepEqual(reportChanges(base, { ...base, adminNote: 'draft' }), { expectedVersion: version, adminNote: 'draft' });
  }
});

test('unavailable plan sources and automatic platform-wide checks stay disabled', async () => {
  assert.equal(hasBaseline([{ plan: 'p', source: 'pending', capacity: 123 }], 'p'), false);
  assert.equal(hasBaseline([{ plan: 'p', source: 'local', capacity: 123 }], 'p'), true);
  const source = await readFile(new URL('../admin/app.js', import.meta.url), 'utf8');
  assert.doesNotMatch(source, /triggerAutoQuotaRefresh/);
  // The only platform-wide check is the button that names it.
  assert.equal(source.split('api.checkAllUsage(').length, 2);
  assert.match(source, /if \(usageAllBtn\) \{\s+runRow\([^;]+api\.checkAllUsage\(/);
});

test('one search covers owner, status and health words, and expiry order puts unknown dates last', () => {
  assert.ok(matchesSearch('  封禁 Team ', ['team@example.test', '', undefined, '封禁']));
  assert.equal(matchesSearch('封禁 other', ['team@example.test', '封禁']), false);
  assert.ok(matchesSearch('', []));
  const list = [{ id: 'none' }, { id: 'late', at: '2027-01-02T00:00:00Z' }, { id: 'soon', at: '2027-01-01T00:00:00Z' }, { id: 'bad', at: 'x' }];
  assert.deepEqual(sortByExpiry(list, 'at').map(a => a.id), ['soon', 'late', 'none', 'bad']);
  assert.equal(list[0].id, 'none');
});

test('admin rotation confirms the refreshed status after a conflict without retrying the write', async t => {
  t.mock.timers.enable({ apis: ['setTimeout'] });
  const modal = get('#modal');
  Object.assign(modal, { showModal() { this.open = true; }, close() { this.open = false; }, querySelector: () => null });
  const grant = { id: 'g', accountId: 'a', deviceId: 'd', status: 'standby', kind: 'share' };
  t.mock.method(api, 'errorLogs', async () => ({}));
  t.mock.method(api, 'state', async () => ({
    role: 'platform', grants: [{ ...grant }], serverTime: new Date().toISOString(), summary: {},
    devices: [], accounts: [], pools: [], tenants: [], auditLogs: [], tokenEvents: [],
  }));
  const gate = Promise.withResolvers(), sent = [];
  t.mock.method(api, 'rotateGrant', (id, target, opts) => {
    sent.push(opts.expectedStatus);
    return gate.promise;
  });
  get('#btn-boot-retry').dispatchEvent(new Event('click'));
  await new Promise(resolve => setImmediate(resolve));
  assert.ok(get('#boot-error').hidden, get('#boot-error-msg').textContent);
  const target = { dataset: { grantRotate: grant.id }, closest: sel => sel === '[data-grant-rotate]' ? target : null };
  get('#workspace').dispatchEvent(Object.defineProperty(new Event('click'), 'target', { value: target }));
  assert.match(get('#modal-body').innerHTML, /不切换当前登录/);
  const result = get('#rotate-ok').onclick();
  grant.status = 'active';
  gate.reject(Object.assign(new Error('状态变化'), { status: 409, code: 'grant_status_changed', currentStatus: 'active' }));
  await result;
  assert.deepEqual(sent, ['standby']);
  assert.match(get('#modal-body').innerHTML, /生效中[^]*客户端登录将随之变更/);
});

test('a delayed row operation clears only buttons it disabled', async () => {
  const ws = get('#workspace');
  const original = ws.querySelectorAll;
  try {
    for (const disabled of [true, false]) {
      const button = () => Object.assign(new Element(), { dataset: { refresh: 'a' }, textContent: '续签' });
      const first = button();
      const current = Object.assign(button(), { disabled });
      const { promise, reject } = Promise.withResolvers();
      const done = runRow(first, '处理中', 'a', () => promise);
      ws.querySelectorAll = () => [current];
      markPendingRows();
      assert.equal(current.disabled, true);
      reject({ status: 401 });
      await done;
      assert.equal(current.disabled, disabled);
      assert.equal(current.textContent, '续签');
    }
  } finally {
    ws.querySelectorAll = original;
  }
});

test('history offsets and filters are local to a tab, and a second click cannot skip a page', async () => {
  const logs = historyFilters('audit');
  logs.tenantId = 'only-audit';
  const { promise, resolve } = Promise.withResolvers();
  const btn = { dataset: { page: '1' }, closest: () => ({ querySelectorAll: () => [btn] }) };
  const event = { target: { closest: () => btn } };
  assert.equal(movePage(event, logs, () => promise), true);
  assert.equal(movePage(event, logs, () => assert.fail('duplicate request')), false);
  assert.deepEqual(historyFilters('swaps'), { offset: 0 });
  assert.deepEqual(historyFilters('token'), { offset: 0 });
  resolve();
  await promise;
  assert.equal(historyFilters('audit').offset, 50);
});

test('grant deadlines skip permanent and past grants, and sticky cells identify the device', () => {
  const devices = ['abcdef001', 'abcdef002'].map(id => ({ name: 'Mac', id }));
  const grants = devices.map(d => ({ deviceId: d.id, deviceName: d.name, accountLabel: '测试账号', kind: 'share', status: 'active' }));
  const html = renderGrants({ grants, devices, accounts: [] });
  for (const device of devices) assert.ok(html.split(/<tr[ >]/).some(row => row.split('</td>')[0].includes(device.id)));
  const list = [{ endsAt: new Date(2000).toISOString() }, {}, { endsAt: new Date(5000).toISOString() }];
  assert.equal(nextGrantExpiry(list, 1999), 1);
  assert.equal(nextGrantExpiry(list, 2000), 3000);
  assert.equal(nextGrantExpiry(list, 5000), Infinity);
});

test('pool occupancy counts accounts separately from grants and missing data', () => {
  const accounts = new Map([['a', { activeGrants: 3 }], ['b', { activeGrants: 0 }]]);
  assert.equal(poolOccupancy(['a', 'b', 'c'], accounts), '1 个在用，1 个空着，共 3 份授权，1 个待核对');
});

test('pool problems are counted by reason', () => {
  const alerts = new Map([['pool:a', '封禁'], ['pool:b', '封禁'], ['pool:c', '需重登'], ['exclusive:d', 'x']]);
  assert.match(poolProblems(['a', 'b', 'c', 'd'], alerts), /3 个有问题：封禁 2，需重登 1/);
  assert.equal(poolProblems(['d'], alerts), '');
});

test('audit search accepts the words that the page shows', () => {
  const tenants = [{ id: 'ten_1', name: '张三' }];
  assert.equal(auditQuery('更新用户', tenants), '更新租户');
  assert.equal(auditQuery('系统任务', tenants), 'scheduler');
  assert.equal(auditQuery('张三', tenants), 'ten_1');
  assert.equal(auditQuery('管理员 张三', tenants), 'ten_1');
  assert.equal(auditQuery('acc_9', tenants), 'acc_9');
});

test('review shows escaped diagnostics and decision time', () => {
  const html = renderSwapRequests([{ status: 'rejected', probeDetail: '<detail>', resolvedAt: '2026-01-02T00:00:00Z' }]);
  assert.match(html, /探测记录.*&lt;detail&gt;/);
  assert.match(html, /处理于 2026/);
});

// The browser suite uses an external Playwright installation, with no live server.
if (process.env.ACCTS_PLAYWRIGHT) test('admin console handles page races, expiry and 409s at three widths', async t => {
  const { chromium } = await import(process.env.ACCTS_PLAYWRIGHT);
  const { fileURLToPath } = await import('node:url');
  const browser = await chromium.launch({ executablePath: process.env.ACCTS_CHROME });
  t.after(() => browser.close());
  for (const width of [390, 768, 1440]) {
    const page = await browser.newPage({ viewport: { width, height: 844 } });
    page.setDefaultTimeout(5000);
    const errors = [];
    page.on('pageerror', e => errors.push(e.message));
    const delayed = Promise.withResolvers();
    const decisionGate = Promise.withResolvers();
    const requests = [];
    const saves = [];
    const decisions = [];
    const rule = { id: 'rule', tenantId: 't', scope: 'pool', targetId: 'p', state: 'enforce', mode: 'plan', status: 'pending',
      name: '测试池', plan: 'plus', period: 'week', basisPoints: 100, version: 1, used: 12, unknownReason: 'missing_weight' };
    const snap = { role: 'platform', summary: { pendingSwapRequests: 1 }, accounts: [], auditLogs: [], tokenEvents: [],
      tenants: [{ id: 't', name: '租户' }], pools: [{ id: 'p', name: '测试池', accountIds: [] }],
      devices: [{ id: 'device-01', name: '同名' }, { id: 'device-02', name: '同名' }],
      grants: [{ id: 'g', status: 'active', accountLabel: '账号甲', deviceId: 'device-01', kind: 'share' }],
      swapRequests: [{ id: 's', status: 'pending', tenantId: 't', probeDetail: '测试详情' }] };
    let offline = false;
    await page.route('**/*', async route => {
      const req = route.request();
      const url = new URL(req.url());
      if (url.hostname !== 'console.invalid') return route.abort();
      const path = url.pathname;
      if (!path.startsWith('/api/')) {
        const file = path === '/admin/' ? 'admin/index.html' : path.slice(1);
        return route.fulfill({ path: fileURLToPath(new URL('../' + file, import.meta.url)) });
      }
      let status = 200, json = {};
      if (path === '/api/state') {
        if (offline) status = 503;
        else json = { ...snap, serverTime: await page.evaluate(() => new Date().toISOString()) };
      } else if (path === '/api/budgets') {
        json = { budgets: [rule] };
      } else if (path === '/api/admin/budgets') {
        saves.push(req.postDataJSON());
        if (saves.length === 1 || saves.length === 3) {
          status = 409;
          Object.assign(rule, saves.length === 1 ? { version: 2, used: 345 } : { version: 3, used: 678 });
        } else json = { budget: rule, affectedDevices: 0 };
      } else if (path.endsWith('/targets')) {
        json = { targets: [{ accountId: 'a', label: '账号甲', eligible: true }] };
      } else if (/\/(approve|reject)$/.test(path)) {
        decisions.push(req.postDataJSON().note);
        await decisionGate.promise;
        status = 409;
        offline = true;
      } else if (path === '/api/audit-logs') {
        const offset = Number(url.searchParams.get('offset'));
        requests.push(offset);
        if (offset) await delayed.promise;
        json = { items: [{ targetId: '目标甲', action: '更新' }], total: 51 };
      } else if (path === '/api/token-events') {
        json = { items: [{ accountLabel: '账号乙' }], total: 160 };
      } else if (path === '/api/swap-requests') {
        json = { items: url.searchParams.get('offset') === '0' ? snap.swapRequests : [], total: 1 };
      }
      await route.fulfill({ status, json });
    });
    const click = sel => page.locator(sel).first().click();
    const tab = async name => {
      if (await page.locator('#btn-mobile-menu').isVisible()) await click('#btn-mobile-menu');
      // Pages that belong together share one entry, and are chosen below the title.
      const home = { grants: 'devices', budgets: 'pools', swaps: 'pools' }[name];
      await click('#sidebar-nav [data-tab="' + (home || name) + '"]');
      if (home) await click('#sub-nav [data-tab="' + name + '"]');
      assert.equal(await page.evaluate(() => document.documentElement.scrollWidth), width);
    };
    const checkColumn = async text => {
      const cell = page.locator('#workspace tbody td').first();
      await cell.waitFor();
      assert.ok((await cell.textContent()).includes(text));
      const box = await cell.boundingBox();
      assert.ok(box.x >= 0 && box.x + box.width <= width, 'the first cell is on the screen');
      assert.equal(await page.evaluate(() => document.documentElement.scrollWidth), width);
    };
    const start = Date.now();
    await page.clock.install({ time: start });
    snap.grants[0].endsAt = new Date(start + 4000).toISOString();
    rule.resetAt = Math.floor((start + 15000) / 1000);
    await page.goto('https://console.invalid/admin/');
    await page.locator('#btn-refresh').waitFor();
    await tab('grants');
    await checkColumn('device-01');
    assert.match(await page.innerText('#workspace'), /剩 .*秒/);
    await page.clock.fastForward(4500);
    assert.match(await page.innerText('#workspace'), /已过期/);
    await tab('pools');
    await tab('audit');
    await checkColumn('更新');
    await click('[data-audit-sub=token]');
    await page.getByText('账号乙').first().waitFor();
    await click('[data-audit-sub=audit]');
    await page.locator('#audit-table-slot [data-key=audit]').waitFor();
    const nextPage = page.waitForRequest(r => r.url().includes('offset=50'));
    await page.locator('[data-page="1"]').evaluate(el => { el.click(); el.click(); });
    await nextPage;
    delayed.resolve();
    await page.getByText(/共 51 条 · 第 2 页/).waitFor();
    assert.deepEqual(requests, [0, 0, 50]);
    await click('[data-audit-sub=swaps]');
    await page.getByText(/^共 1 条$/).waitFor();
    await tab('budgets');
    await click('[data-review-remaining]');
    await page.fill('#budget-editor [name=tokens]', '48');
    await page.fill('#budget-editor [name=reason]', '保留此草稿');
    await click('#budget-preview');
    await page.locator('#review-basis').getByText(/版本 2.*345/).waitFor();
    await click('#budget-preview');
    await page.locator('#budget-save').waitFor();
    assert.deepEqual(saves.map(s => [s.version, s.reason, s.tokens]), [[1, '保留此草稿', 48], [2, '保留此草稿', 48]]);
    await click('#budget-save');
    await page.locator('#review-basis').getByText(/版本 3.*678/).waitFor();
    assert.equal(await page.inputValue('#budget-editor [name=reason]'), '保留此草稿');
    assert.equal(await page.inputValue('#budget-editor [name=tokens]'), '48');
    assert.ok(await page.isHidden('#budget-save'));
    await click('#budget-cancel');
    await page.clock.fastForward(16000);
    await page.getByText(/本期已结束/).waitFor();
    await tab('swaps');
    for (const action of ['approve', 'reject']) {
      await click('[data-swap-' + action + ']');
      await page.fill('#cfm-reason', action);
      const failed = page.waitForResponse(r => r.url().endsWith('/api/state') && r.status() === 503);
      await click('#cfm-ok');
      if (action === 'approve') {
        assert.ok(await page.isDisabled('#cfm-ok'));
        decisionGate.resolve();
      }
      await failed;
      await page.getByText('待核对，请刷新', { exact: true }).waitFor();
      for (const name of ['approve', 'reject']) assert.ok(await page.isDisabled('[data-swap-' + name + ']'));
      offline = false;
      await click('#btn-refresh');
      await page.locator('[data-swap-reject]:enabled').waitFor();
    }
    assert.deepEqual(decisions, ['approve', 'reject']);
    assert.deepEqual(errors, []);
    t.diagnostic(width + 'px passed');
    await page.close();
  }
});

test('a row and its detail share busy state, including replacement controls', async () => {
  const ws = get('#workspace'), original = ws.querySelectorAll;
  const button = id => Object.assign(new Element(), { dataset: { accRefresh: id }, textContent: '续期', disabled: false });
  const first = button('a'), detail = button('a'), other = button('b'), next = button('a');
  const gate = Promise.withResolvers();
  ws.querySelectorAll = () => [first, detail, other];
  const done = runRow(detail, '处理中', 'a', () => gate.promise);
  try {
    assert.deepEqual([first.disabled, detail.disabled, other.disabled], [true, true, false]);
    ws.querySelectorAll = () => [first, next, other];
    markPendingRows();
    assert.equal(next.disabled, true);
  } finally {
    gate.reject({ status: 401 });
    await done;
    ws.querySelectorAll = original;
  }
  assert.deepEqual([first.disabled, detail.disabled, next.disabled], [false, false, false]);
});
