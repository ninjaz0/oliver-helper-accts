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
const { matchesSearch, sortByExpiry, adminAlerts, describeImpact, pageQuery, reportChanges, preserveView, renderSwapRequests } = await import('../admin/app.js');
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
  assert.match(review.text, /主用共享 1 项/);
  assert.match(review.text, /tenant \/ b/);
  assert.equal(describeImpact({ ...impact, enforceRules: [] }).blocked, false);
  assert.throws(() => describeImpact({ ...impact, impactDigest: '' }), /预演/);
});

test('alerts deduplicate overlapping reasons by scope and identifier', () => {
  const alerts = adminAlerts({ accounts: [{ id: '1', mode: 'lease_lost', healthStatus: 'banned' },
    { id: '2', healthStatus: 'auth_invalid' }], exclusiveAccounts: [{ id: '1', status: 'needs_relogin' }] });
  assert.deepEqual([...alerts.keys()], ['pool:1', 'pool:2', 'exclusive:1']);
});

test('manual selection cannot silently become automatic when a candidate disappears', () => {
  const target = Object.assign(new Element(), { dataset: { swapTarget: 'req' }, value: 'removed' });
  target.closest = () => ({ querySelector: () => ({ remove() {} }) });
  const event = new Event('change');
  Object.defineProperty(event, 'target', { value: target });
  // Dispatch through the workspace with a synthetic delegated target.
  get('#workspace').dispatchEvent(event);
  const snap = { swapRequests: [{ id: 'req', status: 'pending' }], accounts: [], tenants: [], pools: [] };
  for (let n = 0; n < 2; n++) {
    const html = renderSwapRequests(snap);
    assert.match(html, /目标失效/);
    assert.match(html, /data-swap-approve="req" disabled/);
  }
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
