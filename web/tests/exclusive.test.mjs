import assert from 'node:assert/strict';
import { test } from 'node:test';
import { createExclusiveAdmin, eligibleUsers, intakePreview, renderExclusiveAdmin } from '../admin/exclusive.js';
import { api, APIError, watchSessionChanges } from '../api.js';
import { exclusiveForUser, exclusivePortal, exclusiveQuota, exclusiveSelect, exclusiveWithChange } from '../exclusive.js';

const email = 'example@example.test';
const now = Date.parse('2026-05-23T18:00:00Z');
const later = new Date(now + 3600000).toISOString();
const earlier = new Date(now - 3600000).toISOString();
const user = { userKind: 'exclusive', id: 'u', name: 'demo', username: 'sample', status: 'active', hasPassword: true, accessMode: 'pool_free', poolIds: [] };
const card = {
  id: 'e', email, planType: 'plus', createdAt: earlier, endsAt: later, status: 'ready', canAssign: true,
  quota: [{ seconds: 18000, remaining: 0, resetAt: later }, { seconds: 604800, remaining: 0.02 }],
};

test('intake preview protects credentials and rejects ambiguous or multiple entries', () => {
  const password = 'test<hidden>9$%!';
  const seed = 'JBSWY3DPEHPK3PXP';
  const line = [email, password, seed].join('----');
  assert.equal(intakePreview(line), 'e***@example.test · 已填写密码和验证器密钥');
  assert.equal(intakePreview(line + '\r\n'), intakePreview(line));
  for (const invalid of [line + '\n' + line, line + '----extra', line.replace(seed, '123456'), line.replace(password, '')]) {
    const preview = intakePreview(invalid);
    assert.doesNotMatch(preview, /已填写/);
    assert.ok(![password, seed, email].some((v) => preview.includes(v)));
  }
});

test('HTTP loopback never opens the private intake form, even if the browser considers it secure', (t) => {
  globalThis.window = { isSecureContext: true, location: { protocol: 'http:' } };
  t.after(() => { delete globalThis.window; });
  let warning;
  const view = createExclusiveAdmin({
    workspace: { addEventListener() {} },
    openModal() { assert.fail('private intake opened on a plaintext page'); },
    toast(message) { warning = message; },
  });
  view.add();
  assert.match(warning, /HTTPS/);
});

test('assignment requires explicit personal ownership and an active non-admin login', () => {
  const candidates = [{ isAdmin: true }, { status: 'suspended' }, { hasPassword: false }, { username: '' },
    { userKind: 'pool' }, { userKind: undefined }, { userKind: 'other' }]
    .map((overrides, id) => ({ ...user, id: String(id), ...overrides }));
  assert.deepEqual(eligibleUsers({ tenants: [...candidates, user], exclusiveAccounts: [{ ...card, tenantId: 'u' }] }), [user]);
});

test('admin only sees allowed operations and untrusted labels are escaped', () => {
  const render = (overrides = {}) => renderExclusiveAdmin({ tenants: [user], exclusiveAccounts: [{ ...card, ...overrides }] });
  assert.match(render(), /data-exclusive="assign"/);
  assert.match(render({ status: 'recheck', canAssign: false }), /复核并分配/);
  for (const status of ['pending', 'quota_pending', 'needs_relogin', 'assigned', 'expired']) {
    assert.doesNotMatch(render({ status }), /data-exclusive="assign"/);
  }
  assert.match(render({ status: 'pending' }), /继续授权/);
  assert.match(render({ status: 'expired', canDiscard: true }), /删除录入/);
  assert.doesNotMatch(render({ status: 'expired' }), /data-exclusive=/);
  assert.match(render({ status: 'needs_relogin' }), /重新授权/);
  assert.doesNotMatch(render({ email: '<img src=x>', quotaError: '<script>test</script>' }), /<(?:script|img)/);
});

test('remaining zero is explicit, a fractional balance stays positive and reset data is not reused', () => {
  const html = exclusiveQuota(card, now);
  assert.match(html, /0% · 已耗尽/);
  assert.match(html, /不足 1%/);
  assert.match(html, /重置/);
  const reset = exclusiveQuota(card, Date.parse(later));
  assert.doesNotMatch(reset, /已耗尽/);
  assert.match(reset, /5 小时 · 待更新/);
  assert.match(reset, /周额度/);
  const partial = exclusiveQuota({ ...card, quota: card.quota.slice(1), quotaError: '重新核验' }, now);
  assert.match(partial, /5 小时 · 待更新/);
  assert.doesNotMatch(exclusiveQuota({ ...card, planType: 'pro' }, now), /5 小时/);
});

test('portal switches tenant safely and removes only the card at its exact deadline', () => {
  const current = { ...card, status: 'assigned', tenantId: 'u' };
  const next = { ...current, id: 'next', endsAt: new Date(now + 7200000).toISOString() };
  const snap = { exclusiveAccounts: [current, next, { ...current, status: 'expired' }, { ...current, tenantId: 'other' }, card] };
  assert.deepEqual(exclusiveForUser(snap, 'u', now), [current, next]);
  assert.deepEqual(exclusiveForUser(snap, 'u', Date.parse(later)), [next]);
  assert.deepEqual(exclusiveForUser(snap, '', now), []);
  assert.doesNotMatch(exclusivePortal([{ ...current, email: '<b>test</b>' }], now), /<b>/);
  assert.match(exclusivePortal([], now), /暂无可用的独享账号/);
});

test('a poll during recheck keeps the row busy, then uses the new proof and fresh user list', async (t) => {
  let snap = { role: 'platform', tenants: [user], exclusiveAccounts: [{ ...card, sampleId: 'old' }] };
  const second = { ...user, id: 'new', username: 'other' };
  const calls = [];
  let finishCheck, finishGrant;
  const check = new Promise((resolve) => { finishCheck = resolve; });
  const granted = new Promise((resolve) => { finishGrant = resolve; });
  t.mock.method(api, 'checkExclusive', () => check);
  t.mock.method(api, 'assignExclusive', async (...args) => {
    calls.push(args);
    if (calls.length === 1) throw new APIError('资格已变更', 409);
    return granted;
  });

  // Only the events and form controls used by the assignment dialog.
  let click, body, controls, locked;
  const workspace = {
    addEventListener(_, fn) { click = fn; },
    querySelector(sel) { return sel === '#exclusive-slot' ? this : true; },
  };
  const node = () => ({ isConnected: true, dataset: {}, querySelector: (sel) => controls[sel], replaceChildren() {} });
  globalThis.document = node();
  globalThis.Option = class {};
  t.after(() => { delete globalThis.document; delete globalThis.Option; });
  const view = createExclusiveAdmin({
    workspace, snapshot: () => snap,
    openModal(_, html) {
      body = html;
      controls = Object.fromEntries(['assign', 'confirm', 'owner', 'cancel', 'checking', 'error'].map((key) => ['#exclusive-' + key, node()]));
    },
    closeModal() { body = ''; },
    setModalLocked(flag) { locked = flag; },
    toast() {},
    async refreshState() {
      snap = { ...snap, tenants: [{ ...user, status: 'suspended' }, second], exclusiveAccounts: [{ ...card, sampleId: 'new' }] };
      view.render(snap);
    },
  });
  const submit = () => controls['#exclusive-assign'].onsubmit({ preventDefault() {} });
  click({ target: { closest: () => ({ dataset: { exclusive: 'assign', id: card.id } }) } });
  controls['#exclusive-owner'].value = user.id;
  await submit();
  assert.equal(controls['#exclusive-confirm'].textContent, '重新核验');
  await submit();
  assert.equal(calls.length, 1, 'Enter after 409 must not submit the stale proof');
  view.render(snap);
  assert.match(workspace.innerHTML, /disabled>核验中/);
  assert.doesNotMatch(workspace.innerHTML, /data-exclusive="assign"/);
  finishCheck(snap.exclusiveAccounts[0]);
  await new Promise((resolve) => setImmediate(resolve));
  assert.match(body, /value="new"/);
  assert.doesNotMatch(body, /value="u"/);
  controls['#exclusive-owner'].value = second.id;
  const final = submit();
  assert.ok(locked && controls['#exclusive-cancel'].disabled);
  assert.deepEqual(calls, [[card.id, 'u', 'old'], [card.id, 'new', 'new']]);
  finishGrant({ ok: true });
  await final;
  assert.equal(locked, false);
});

test('tabs clear their current identity when another tab changes the login', async (t) => {
  let channel;
  const events = [];
  const sent = [];
  globalThis.window = {
    location: { reload() { events.push('reload'); } },
    addEventListener() {},
    BroadcastChannel: class {
      constructor() { channel = this; }
      postMessage(message) { sent.push(message); }
    },
  };
  t.after(() => { delete globalThis.window; });
  t.mock.method(globalThis, 'fetch', async () => Response.json({ ok: true }));
  watchSessionChanges(() => events.push('clear'));
  await api.loginCredentials('example', 'test-value');
  await api.logout();
  assert.deepEqual(sent, ['changed', 'changed']);
  channel.onmessage({ data: sent[0] });
  assert.deepEqual(events, ['clear', 'reload']);
});

test('each computer has its own card, and only usable cards can be selected', () => {
  const active = { ...card, tenantId: user.id, status: 'assigned' };
  const other = { ...active, id: 'e"><img src=x>', quota: [{ seconds: 18000, remaining: 50, resetAt: later }, { seconds: 604800, remaining: 40 }] };
  const empty = { ...active, id: 'empty' };
  const blocked = { ...active, id: 'blocked', status: 'needs_relogin' };
  const tenant = { ...user, exclusiveAutoSwitch: true };
  const cards = [other, empty, active, blocked];
  const devices = [{ id: 'd1', name: 'Mac <b>', status: 'active', exclusiveCurrentId: active.id, exclusiveAllExhausted: true },
    { id: 'd2', name: '办公室', status: 'active', exclusiveCurrentId: other.id }, { id: 'd3', name: '旧电脑', status: 'revoked', exclusiveCurrentId: other.id }];
  const html = exclusivePortal(cards, now, tenant, false, devices);
  assert.match(html, /Mac &lt;b&gt;/);
  assert.match(html, /办公室/);
  assert.doesNotMatch(html, /<img|<b>|旧电脑/);
  assert.match(exclusivePortal([other], now, tenant, false, []), /没有电脑使用/);
  assert.equal(html.match(/badge--warn">已耗尽/g).length, 2, 'exhausted cards carry a badge');
  assert.match(html, /data-exclusive-auto-switch[^>]*checked/);
  assert.match(html, /各自切到下一个仍有额度的账号/);
  assert.match(html, /额度未知的账号不会被选中/);
  assert.doesNotMatch(exclusivePortal([], now, user), /额度用完自动切换下一个账号/);
  assert.match(exclusivePortal([{ ...other, planType: 'pro' }], now, user), /账号周额度用完时/);
  assert.match(exclusivePortal(cards, now, tenant, true), /data-exclusive-auto-switch[^>]*disabled/);

  const first = exclusiveSelect(devices[0], cards, now);
  assert.match(first, /data-exclusive-device="d1" aria-label="Mac &lt;b&gt; 使用的账号"/);
  assert.match(first, new RegExp(`value="${active.id}" selected`));
  assert.match(first, /value="empty" disabled/);
  assert.match(first, /value="e&quot;&gt;&lt;img src=x&gt;" >/);
  assert.doesNotMatch(first, /<img|value="blocked"/);
  assert.match(first, /额度已用完，暂无可用的替代账号/);
  assert.match(exclusiveSelect({ ...devices[1], exclusiveCurrentId: '' }, cards, now), /请选择账号/);
  assert.match(exclusiveSelect({ ...devices[1], exclusiveCurrentId: 'blocked' }, cards, now), /value="blocked" selected>[^<]*不可用/);
  assert.match(exclusiveSelect(devices[1], cards, now, true), /<select[^>]*disabled/);
  assert.match(exclusiveSelect(devices[1], [], now), /暂无可用账号/);
  assert.match(renderExclusiveAdmin({ tenants: [tenant], exclusiveAccounts: cards, devices }), /1 台电脑使用/);
});

test('a choice being saved is shown over an older snapshot', () => {
  const devices = [{ id: 'd1', status: 'active', exclusiveCurrentId: 'a', exclusiveAllExhausted: true }, { id: 'd2', status: 'active', exclusiveCurrentId: 'a' }];
  const tenant = { ...user, exclusiveAutoSwitch: false };
  assert.deepEqual(exclusiveWithChange(tenant, devices), { tenant, devices });
  const card = exclusiveWithChange(tenant, devices, { deviceId: 'd1', cardId: 'b' });
  assert.deepEqual(card.devices.map((d) => [d.exclusiveCurrentId, !!d.exclusiveAllExhausted]), [['b', false], ['a', false]]);
  assert.equal(devices[0].exclusiveCurrentId, 'a', 'the snapshot itself is untouched');
  const auto = exclusiveWithChange(tenant, devices, { enabled: true });
  assert.ok(auto.tenant.exclusiveAutoSwitch && auto.devices === devices);
});

test('current card and auto-switch requests omit tenantId for ordinary users and surface conflicts', async (t) => {
  const requests = [];
  t.mock.method(globalThis, 'fetch', async (path, opts) => {
    requests.push([opts.method, path, JSON.parse(opts.body)]);
    return path.endsWith('/current') && requests.length > 2
      ? Response.json({ error: '账号已到期' }, { status: 409 }) : Response.json({ ok: true });
  });
  await api.setExclusiveCurrent('x', 'd1');
  await api.setExclusiveAutoSwitch(false);
  await assert.rejects(api.setExclusiveCurrent('y', 'd2', 'u'), { status: 409, message: '账号已到期' });
  await api.setExclusiveAutoSwitch(true, 'u');
  assert.deepEqual(requests, [
    ['POST', '/api/exclusive/current', { id: 'x', deviceId: 'd1' }],
    ['PUT', '/api/exclusive/auto-switch', { enabled: false }],
    ['POST', '/api/exclusive/current', { id: 'y', deviceId: 'd2', tenantId: 'u' }],
    ['PUT', '/api/exclusive/auto-switch', { enabled: true, tenantId: 'u' }],
  ]);
});

test('exclusive selection, dispatch, acknowledgment and revocation are separate evidence', () => {
  const assigned = { ...card, status: 'assigned' };
  const d = { id: 'd', status: 'active', name: 'Mac', hosting: true, exclusiveCurrentId: card.id };
  for (const [exclusiveDeliveryState, label] of [
    ['selected', '已选定，待同步'], ['pending_sync', '已下发，待客户端确认'],
    ['confirmed', '托管已确认'], ['revoked', '已吊销'],
  ]) {
    const html = exclusivePortal([assigned], now, user, false, [{ ...d, exclusiveDeliveryState, exclusiveConfirmedAt: earlier }]);
    assert.ok(html.includes(label));
    assert.equal(html.includes('badge--success'), exclusiveDeliveryState === 'confirmed');
  }
  const change = exclusiveWithChange(user, [{ ...d, exclusiveDeliveryState: 'confirmed', exclusiveConfirmedAt: earlier }],
    { deviceId: d.id, cardId: 'new' }).devices[0];
  assert.equal(change.exclusiveDeliveryState, 'selected');
  assert.equal(change.exclusiveConfirmedAt, '');
});

test('enabled switch can be disabled without usable cards and uncertain readings never round to full', () => {
  const html = exclusivePortal([], now, { ...user, exclusiveAutoSwitch: true, hasExclusiveHistory: true });
  assert.match(html, /data-exclusive-auto-switch[^>]*checked/);
  assert.match(html, /续期/);
  assert.match(html, /到期时.*回退/);
  const sample = { ...card, quota: [{ seconds: 604800, remaining: 99.999, resetAt: later }] };
  assert.match(exclusiveQuota(sample, now), /&gt;99.99%/);
  for (const q of [exclusiveQuota(sample, { now: () => now, inBand: () => true }),
    exclusiveQuota({ ...sample, quotaUpdatedAt: earlier }, now)]) {
    assert.match(q, /待核验/);
    assert.doesNotMatch(q, /99.99%|100%/);
  }
});
