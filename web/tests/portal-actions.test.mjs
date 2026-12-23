import assert from 'node:assert/strict';
import { test } from 'node:test';
import { setImmediate as drain } from 'node:timers/promises';
import { api, APIError } from '../api.js';

// Only controls touched by the portal handlers. Each modal gets fresh fields.
async function portal(t, { userKind = 'pool', status = 'standby', budgets = [] } = {}) {
  const controls = new Map();
  const doc = new EventTarget();
  class Element extends EventTarget {
    ownerDocument = doc;
    classList = { toggle() {}, add() {} };
    dataset = {};
    isConnected = true;
    contains() { return false; }
    setAttribute() {}
    appendChild() {}
    insertBefore() {}
    querySelectorAll() { return []; }
    querySelector(selector) { return selector === 'input[value="follow"]' ? { checked: true } : null; }
    replaceChildren() { this.innerHTML = ''; }
    focus() { doc.activeElement = this; }
    showModal() { this.open = true; }
    close() { this.open = false; }
    set innerHTML(html) {
      this.html = html;
      if (this === controls.get('#pm-body') || this === controls.get('#pm-foot')) {
        for (const key of controls.keys()) {
          if (controls.get(key).parent === this) controls.delete(key);
        }
        for (const [, id] of html.matchAll(/ id="([\w-]+)"/g)) {
          controls.set('#' + id, Object.assign(new Element(), { parent: this }));
        }
      }
    }
    get innerHTML() { return this.html; }
  }
  const $ = selector => {
    if (!/^#[\w-]+$/.test(selector)) return null;
    if (!controls.has(selector) && !/^#(pg-|ps-|confirm-action)/.test(selector)) controls.set(selector, new Element());
    return controls.get(selector);
  };
  globalThis.document = Object.assign(doc, { querySelector: $, querySelectorAll: () => [],
    activeElement: new Element(), createElement: () => new Element() });
  globalThis.window = Object.assign(new EventTarget(), { setTimeout() {} });
  globalThis.requestAnimationFrame = () => {};
  t.after(() => { delete globalThis.document; delete globalThis.window; delete globalThis.requestAnimationFrame; });
  const base = Date.parse('2026-12-22T00:00:00Z');
  let elapsed = 0;
  t.mock.timers.enable({ apis: ['setTimeout'] });
  t.mock.method(performance, 'now', () => elapsed);
  t.mock.method(Date, 'now', () => base + elapsed);
  const tenant = { id: 't', name: '测试', userKind, accessMode: 'pool_free', pools: [{ poolId: 'p', poolName: 'P' }] };
  const account = { id: 'a', poolIds: ['p'], dispatchMode: 'share', mode: 'idle', refreshOwner: 'server' };
  const grant = { id: 'g', tenantId: 't', deviceId: 'd', accountId: 'a', status, kind: 'share',
    endsAt: new Date(base + 1000).toISOString() };
  const snapshot = { tenantId: 't', role: 'tenant', tenants: [tenant], accounts: [account], grants: [grant],
    devices: ['d', 'd2', 'd3'].map(id => ({ id, tenantId: 't', status: 'active' })) };
  const read = () => structuredClone({ ...snapshot, serverTime: new Date(base + elapsed).toISOString() });
  const state = t.mock.method(api, 'state', async () => read());
  t.mock.method(api, 'usageDevices', async () => ({ devices: [] }));
  t.mock.method(api, 'getUsageReport', async () => ({ by: 'device', summary: {}, breakdown: [], daily: [] }));
  t.mock.method(api, 'budgets', async () => ({ budgets }));
  t.mock.method(api, 'getBudgetEligibility', async () => ({ tenantId: 't', eligibility: { a: { canGrant: true, canSwapOut: true } } }));
  await import('../portal.js?' + encodeURIComponent(t.name));
  await drain();
  assert.equal($('#portal-app').hidden, false, $('#portal-boot-err-msg').textContent);
  return { $, tenant, grant, read, state,
    act: dataset => $('#portal-content').onclick({ target: { closest: () => ({ dataset }) } }),
    advance(ms) { elapsed += ms; t.mock.timers.tick(ms); },
  };
}

test('a standby rotation conflict reads back the new state and requires another click', async t => {
  const { $, act, grant } = await portal(t);
  const gate = Promise.withResolvers(), statuses = [];
  t.mock.method(api, 'rotateGrant', async (id, target, opts) => {
    statuses.push(opts.expectedStatus);
    if (statuses.length === 1) return gate.promise;
    return { status: 'active' };
  });
  act({ pRotate: 'g' });
  assert.match($('#pm-body').innerHTML, /不切换当前登录/);
  const first = $('#confirm-action').onclick();
  grant.status = 'active';
  gate.reject(new APIError('变化', 409, { code: 'grant_status_changed', currentStatus: 'active' }));
  await first;
  assert.deepEqual(statuses, ['standby']);
  assert.match($('#pm-body').innerHTML, /生效中.*客户端登录将随之变更/);
  await $('#confirm-action').onclick();
  assert.deepEqual(statuses, ['standby', 'active']);
  await drain();
});

test('newly issued pair is excluded on reopen while state readback is blocked', async t => {
  const { $, act, state, read } = await portal(t);
  const gate = Promise.withResolvers();
  state.mock.mockImplementation(() => gate.promise);
  t.mock.method(api, 'createGrant', async () => ({ id: 'g2', status: 'active' }));
  act({ pAction: 'grant' });
  assert.equal($('#pg-dev').value, 'd2');
  await $('#pg-form').onsubmit({ preventDefault() {} });
  act({ pAction: 'grant' });
  assert.equal($('#pg-dev').value, 'd3');
  assert.match($('#pg-dev').innerHTML, /value="d2" disabled/);
  gate.resolve(read());
  await drain();
});

const grants = n => new RegExp(`生效授权</span>\\s*<span class="quota-card__num">${n}<`);

test('deadline repaints grant and disables rotation while snapshot refresh fails', async t => {
  const { $, act, state, advance } = await portal(t, { status: 'active' });
  act({ pRotate: 'g' });
  assert.ok(!$('#confirm-action').disabled);
  state.mock.mockImplementation(async () => { throw new APIError('离线', 503); });
  assert.match($('#portal-content').innerHTML, grants(1));
  advance(1000);
  await drain();
  const html = $('#portal-content').innerHTML;
  assert.ok($('#confirm-action').disabled);
  assert.match($('#pm-body').textContent, /待核对/);
  assert.match(html, grants(0));
  assert.match(html, /quota-card__hint">待核对 1</);
  assert.doesNotMatch(html, />生效</);
  assert.match(html, /data-p-rotate="g" disabled/);
  assert.match(html, /badge--warn">待核对/);
});

test('a mode change during an exclusive write keeps an explicit result warning open', async t => {
  const { $, tenant } = await portal(t, { userKind: 'exclusive' });
  const gate = Promise.withResolvers();
  let signal;
  t.mock.method(api, 'setExclusiveAutoSwitch', (_, __, opts) => {
    signal = opts.signal;
    return gate.promise;
  });
  $('#portal-content').onchange({ target: { matches: () => true, dataset: {}, checked: true } });
  assert.equal($('#portal-modal').dataset.phase, 'pending');
  tenant.userKind = 'pool';
  document.dispatchEvent(new Event('visibilitychange'));
  await drain();
  assert.ok(signal.aborted);
  assert.ok($('#portal-modal').open);
  assert.match($('#pm-body').innerHTML, /原操作结果待核对/);
  gate.resolve({});
  await drain();
  assert.match($('#pm-body').innerHTML, /原操作结果待核对/);
});

test('the budget timer hides old adjustments and stops an open rotation before grant expiry', async t => {
  const budgets = [{ tenantId: 't', scope: 'account', visibleAccountId: 'a', id: 'rule', state: 'enforce',
    status: 'ok', mode: 'tokens', period: 'day', tokens: 20, limit: 22, used: 0, extra: 2, remaining: 22,
    resetAt: '2026-12-22T00:00:00.500Z', next: { mode: 'tokens', period: 'week', tokens: 30 } }];
  const { $, act, state, advance } = await portal(t, { budgets });
  state.mock.mockImplementation(async () => { throw new APIError('离线', 503); });
  act({ pRotate: 'g' });
  assert.match($('#portal-budgets').innerHTML, /下期生效[^]*本期补额/);
  advance(500);
  await drain();
  assert.ok($('#confirm-action').disabled);
  assert.match($('#portal-content').innerHTML, /data-p-rotate="g" disabled/);
  assert.match($('#portal-budgets').innerHTML, /新周期待核对/);
  assert.doesNotMatch($('#portal-budgets').innerHTML, /下期生效|本期补额/);
});
