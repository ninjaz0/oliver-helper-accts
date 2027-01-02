import assert from 'node:assert/strict';
import { test } from 'node:test';
import { cleanNote, editPayload, loginList, loginModeNote, noteError, noteField, openLogins } from '../admin/card-logins.js';
import { accountDetail, accountItems, accountList, chooseAccounts } from '../admin/accounts.js';
import { createExclusiveAdmin, eligibleUsers, intakePreview } from '../admin/exclusive.js';
import { keepSource, lastSource, mailTrouble, proofSite, sourceError, sourceOptions } from '../admin/mail-sources.js';
import { api, APIError, watchSessionChanges } from '../api.js';
import { cardsInService, exclusiveExhausted, exclusiveForUser, exclusiveQuota, exclusiveSelect, exclusiveWithChange } from '../exclusive.js';

import { cardWindows, exclusiveHome, poolWindows, remains, trouble } from '../home.js';

const exclusivePortal = (cards, clock, tenant = {}, busy = false, devices = [], market = null) => exclusiveHome({ cards, clock, tenant, busy, devices, market });
// The console shows an account twice: its row, and the pane with everything.
const renderExclusiveAdmin = (snap) => accountItems(snap, { clock: now }).map(i => accountList([i]) + accountDetail(i, { clock: now })).join('');
const email = 'example@example.test';
const now = Date.parse('2026-05-23T18:00:00Z');
const later = new Date(now + 3600000).toISOString();
const earlier = new Date(now - 3600000).toISOString();
const user = { userKind: 'exclusive', id: 'u', name: 'demo', username: 'sample', status: 'active', hasPassword: true, accessMode: 'pool_free', poolIds: [] };
const card = {
  id: 'e', email, planType: 'plus', createdAt: earlier, endsAt: later, status: 'ready', serviceDays: 28, canAssign: true, quotaValidUntil: later, autoCandidate: false,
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
  assert.match(intakePreview(line + '----https://mail.example.test/r?key=k'), /有取信链接$/);
  assert.match(intakePreview(line + '----http://mail.example.test'), /https/);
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

test('assignment requires explicit personal ownership and an active login', () => {
  const candidates = [{ status: 'suspended' }, { hasPassword: false }, { username: '' },
    { userKind: 'pool' }, { userKind: undefined }, { userKind: 'other' }]
    .map((overrides, id) => ({ ...user, id: String(id), ...overrides }));
  assert.deepEqual(eligibleUsers({ tenants: [...candidates, user], exclusiveAccounts: [{ ...card, tenantId: 'u' }] }), [user]);
  const admin = { ...user, id: 'a', isAdmin: true };
  assert.deepEqual(eligibleUsers({ tenants: [admin, user] }), [admin, user], 'administrators use accounts too');
});

test('admin only sees allowed operations and untrusted labels are escaped', () => {
  const render = (overrides = {}) => renderExclusiveAdmin({ tenants: [user], exclusiveAccounts: [{ ...card, ...overrides }] });
  assert.match(render(), /data-exclusive="assign"/);
  for (const status of ['pending', 'renewing', 'needs_relogin', 'assigned', 'expired']) {
    assert.doesNotMatch(render({ status, canAssign: false }), /data-exclusive="assign"/);
    assert.match(render({ status, canAssign: false }), /data-acc-del="e"[^]*?删除/);
  }
  assert.match(render({ status: 'pending' }), /继续授权/);
  assert.match(render({ status: 'expired', canDiscard: true }), /data-acc-del="e"[^]*?删除/);
  assert.doesNotMatch(render({ status: 'expired' }), /data-exclusive=/);
  assert.match(render({ status: 'expired', tenantId: 'u' }), /data-exclusive="manage"/);
  assert.deepEqual(editPayload({ status: 'expired' }, { hideInfo: true, password: 'ignored' }), { body: { hideInfo: true } });
  assert.match(render({ status: 'needs_relogin' }), /重新授权/);
  assert.match(render({ endsAt: '' }), /交付后 28 天/);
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
  assert.match(exclusivePortal([], now), /还没有账号[^]*data-home-go="shop"/);
});

// Only the events and form controls used by the assignment dialog.
function assignmentDialog(t, first, refreshed) {
  let snap = first;
  let click, close;
  const ui = { controls: {}, toasts: [], title: '' };
  const node = () => ({
    isConnected: true, dataset: {}, focus() {}, querySelector: sel => (ui.controls[sel] ??= node()),
    replaceChildren(...children) { this.children = children; },
    get firstElementChild() { return this.first ??= node(); },
    get parentElement() { return this.parent ??= node(); },
  });
  const workspace = {
    addEventListener(_, fn) { click = fn; },
    querySelector(sel) { return sel === '#exclusive-slot' ? this : true; },
  };
  globalThis.document = node();
  globalThis.Option = class { constructor(text, value) { Object.assign(this, { text, value }); } };
  t.after(() => { close?.(); delete globalThis.document; delete globalThis.Option; });
  const closeModal = () => {
    for (const el of Object.values(ui.controls)) el.isConnected = false;
    const fn = close;
    close = null;
    ui.title = '';
    fn?.();
  };
  createExclusiveAdmin({
    workspace, snapshot: () => snap, clock: { now: () => now }, closeModal,
    openModal(title, _html, _foot, { onClose } = {}) {
      closeModal();
      ui.controls = {};
      ui.title = title;
      close = onClose;
    },
    setModalLocked(flag) { ui.locked = flag; },
    toast(message) { ui.toasts.push(message); },
    redraw() {},
    async refreshState() { snap = refreshed(snap); return { adopted: true }; },
  });
  ui.open = () => click({ target: { closest: () => ({ dataset: { exclusive: 'assign', id: card.id } }) } });
  ui.submit = () => ui.controls['#exclusive-assign'].onsubmit({ preventDefault() {} });
  ui.users = () => ui.controls['#exclusive-owner'].children.map(o => o.value);
  ui.at = name => ui.controls['#exclusive-' + name];
  return ui;
}
const second = { ...user, id: 'new', username: 'other', name: '乙' };
const ready = card;

test('a card is assigned without a quota reading, and says who is waiting for one', async (t) => {
  const calls = [];
  t.mock.method(api, 'assignExclusive', async (...args) => { calls.push(args); return { ok: true }; });
  t.mock.method(api, 'shopAdmin', async () => ({ overview: { waiting: { plus: 3 } } }));
  const ui = assignmentDialog(t, { role: 'platform', tenants: [user], exclusiveAccounts: [{ ...ready, quota: undefined, quotaError: '额度读取失败' }] }, snap => snap);
  ui.open();
  await new Promise((resolve) => setImmediate(resolve));
  assert.equal(ui.at('queue').hidden, false);
  assert.match(ui.at('queue').firstElementChild.textContent, /3 个 Plus 订单在排队/);
  assert.match(ui.at('review').textContent, /服务 28 天.*不可撤回.*重新授权不会更改服务期限/);
  ui.at('owner').value = user.id;
  await ui.submit();
  assert.deepEqual(calls, [[card.id, 'u', 28]]);
  assert.equal(ui.locked, false);
  assert.match(ui.toasts.at(-1), /已分配给 demo/);
});

test('an administrator is marked in the list, and no price is asked or saved', async (t) => {
  const calls = [];
  t.mock.method(api, 'shopAdmin', async () => ({ overview: {} }));
  t.mock.method(api, 'assignExclusive', async (...args) => { calls.push(args); });
  const saved = t.mock.method(api, 'saveFinance', async () => {});
  const admin = { ...second, isAdmin: true };
  const ui = assignmentDialog(t, { role: 'platform', tenants: [user, admin], exclusiveAccounts: [ready] }, snap => snap);
  ui.open();
  const price = ui.controls['input[name="sale"]'];
  assert.equal(ui.at('owner').children[2].text, '乙（管理员） · other');
  price.value = '88';
  ui.at('owner').value = admin.id;
  ui.at('owner').onchange();
  assert.equal(price.parentElement.hidden, true);
  await ui.submit();
  assert.deepEqual(calls, [[card.id, 'new', 28]]);
  assert.equal(saved.mock.callCount(), 0);
  ui.open();
  ui.at('owner').value = user.id;
  ui.at('owner').onchange();
  assert.equal(ui.controls['input[name="sale"]'].parentElement.hidden, false);
});

test('a card with fewer days takes nothing from the orders that wait', async (t) => {
  const asked = t.mock.method(api, 'shopAdmin', async () => ({ overview: { waiting: { plus: 3 } } }));
  const ui = assignmentDialog(t, { role: 'platform', tenants: [user], exclusiveAccounts: [{ ...ready, serviceDays: 20 }] }, snap => snap);
  ui.open();
  await new Promise((resolve) => setImmediate(resolve));
  assert.equal(asked.mock.callCount(), 0);
  assert.match(ui.at('review').textContent, /服务 20 天/);
});

test('an assignment is agreed to again when the days have changed', async (t) => {
  t.mock.method(api, 'shopAdmin', async () => ({ overview: {} }));
  t.mock.method(api, 'assignExclusive', async () => { throw new APIError('有效天数已改为 7 天', 409, { code: 'days_changed' }); });
  const ui = assignmentDialog(t, { role: 'platform', tenants: [user], exclusiveAccounts: [ready] }, snap => ({ ...snap, exclusiveAccounts: [{ ...ready, serviceDays: 7 }] }));
  ui.open();
  ui.at('owner').value = user.id;
  await ui.submit();
  assert.equal(ui.title, '');
  assert.match(ui.toasts.at(-1), /7 天/);
});

test('an ineligible user can be replaced while nobody owns the card', async (t) => {
  const calls = [];
  t.mock.method(api, 'shopAdmin', async () => { throw new APIError('不可用', 503); });
  t.mock.method(api, 'assignExclusive', async (...args) => {
    calls.push(args);
    if (calls.length === 1) throw new APIError('用户不符合条件', 409, { code: 'tenant_ineligible' });
  });
  const ui = assignmentDialog(t, { role: 'platform', tenants: [user, second], exclusiveAccounts: [ready] }, snap => snap);
  ui.open();
  ui.at('owner').value = user.id;
  ui.at('agree').checked = true;
  await ui.submit();
  assert.deepEqual(ui.users(), ['', 'new']);
  assert.equal(ui.at('agree').checked, false, 'the new choice needs its own confirmation');
  assert.match(ui.at('error').textContent, /改选其他用户/);
  ui.at('owner').value = second.id;
  await ui.submit();
  assert.deepEqual(calls, [[card.id, 'u', 28], [card.id, 'new', 28]]);
});

test('a lost reply closes the dialog only when the server shows who owns the card', async (t) => {
  t.mock.method(api, 'assignExclusive', async () => { throw new APIError('请求超时', 0); });
  const ui = assignmentDialog(t, { role: 'platform', tenants: [user, second], exclusiveAccounts: [ready] }, snap => ({
    ...snap, exclusiveAccounts: [{ ...ready, canAssign: false, status: 'assigned', tenantId: second.id }],
  }));
  ui.open();
  ui.at('owner').value = user.id;
  await ui.submit();
  assert.equal(ui.title, '');
  assert.match(ui.toasts.at(-1), /已归属 乙，未作更改/);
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
  await api.signIn({ username: 'example', password: 'test-value' });
  await api.logout();
  assert.deepEqual(sent, ['changed', 'changed']);
  channel.onmessage({ data: sent[0] });
  assert.deepEqual(events, ['clear', 'reload']);
});

test('each computer has its own card, and only usable cards can be selected', () => {
  const active = { ...card, tenantId: user.id, status: 'assigned' };
  const other = { ...active, id: 'e"><img src=x>', autoCandidate: true, quota: [{ seconds: 18000, remaining: 50, resetAt: later }, { seconds: 604800, remaining: 40 }] };
  const empty = { ...active, id: 'empty' };
  const blocked = { ...active, id: 'blocked', status: 'needs_relogin' };
  const tenant = { ...user, exclusiveAutoSwitch: true };
  const cards = [other, empty, active, blocked];
  const devices = [{ id: 'd1', name: 'Mac <b>', status: 'active', exclusiveCurrentId: active.id, exclusiveAllExhausted: true },
    { id: 'd2', name: '办公室', status: 'active', exclusiveCurrentId: other.id }, { id: 'd3', name: '旧电脑', status: 'revoked', exclusiveCurrentId: other.id }];
  const html = exclusivePortal(cards, now, tenant, false, devices);
  assert.match(html, /Mac &lt;b&gt;/);
  assert.match(html, /办公室/);
  assert.doesNotMatch(html, /<img|<b>/);
  assert.doesNotMatch(html, /data-home-device="d3"|data-p-revoke="d3"/, 'a removed computer offers nothing');
  assert.match(exclusivePortal([other], now, tenant, false, []), /还没有电脑在用/);
  assert.match(html, /额度用完了/, 'the account in use says that it is empty');
  assert.match(html, /data-key="empty"[^]*?row-why">额度用完</, 'so does one that could be chosen');
  assert.doesNotMatch(html, /data-card="(empty|blocked)"/, 'and neither can be switched to');
  assert.match(html, /data-exclusive-auto-switch[^>]*checked/);
  assert.doesNotMatch(exclusivePortal([], now, user), /额度用完自动切换/);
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
  assert.match(renderExclusiveAdmin({ tenants: [tenant], exclusiveAccounts: cards, devices }), /正在使用<\/span><span>1 台电脑/);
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

test('a computer says in plain words how far a switch has come', () => {
  const assigned = { ...card, status: 'assigned', quota: [] };
  const d = { id: 'd', status: 'active', name: 'Mac', hosting: true, online: true, exclusiveCurrentId: card.id };
  const page = (over) => exclusivePortal([assigned], now, user, false, [{ ...d, exclusiveConfirmedAt: earlier, ...over }]);
  for (const exclusiveDeliveryState of ['selected', 'pending_sync']) {
    assert.match(page({ exclusiveDeliveryState }), /正在切换账号/);
    assert.match(page({ exclusiveDeliveryState, hosting: false, online: false }), /上线后切换账号/);
  }
  assert.match(page({ exclusiveDeliveryState: 'confirmed' }), /dot--online"><\/span>在线</);
  assert.match(page({ localState: 'conflict', hosting: false }), /请在这台电脑上打开 Oliver ACCTS/);
  assert.match(page({ status: 'revoked' }), /已移除/);
  assert.doesNotMatch(page({ exclusiveDeliveryState: 'selected' }), /待同步|待核验|托管/);
  const change = exclusiveWithChange(user, [{ ...d, exclusiveDeliveryState: 'confirmed', exclusiveConfirmedAt: earlier }],
    { deviceId: d.id, cardId: 'new' }).devices[0];
  assert.equal(change.exclusiveDeliveryState, 'selected');
  assert.equal(change.exclusiveConfirmedAt, '');
});

test('automatic switching shows with two accounts in service, and uncertain readings never round to full', () => {
  const html = exclusivePortal([], now, { ...user, exclusiveAutoSwitch: true, hasExclusiveHistory: true });
  assert.doesNotMatch(html, /auto-switch|切换规则/);
  assert.match(html, /账号已到期[^]*去商店/);
  const one = { ...card, id: 'one', status: 'assigned', endsAt: later };
  for (const [cards, n] of [[[one], 1], [[one, { ...one, id: 'old', endsAt: earlier }], 1], [[one, { ...one, id: 'old', status: 'expired' }], 1],
    [[one, { ...one, id: 'two' }], 2], [[one, { ...one, id: 'two', status: 'needs_relogin' }], 2], [[one, { ...one, id: 'two', status: 'fault', endsAt: '' }], 2]]) {
    assert.equal(cardsInService(cards, now), n);
    assert.equal(cardsInService(cards, { now: () => now }), n, 'the portal passes its clock');
    for (const exclusiveAutoSwitch of [false, true]) {
      const page = exclusivePortal(cards, now, { ...user, exclusiveAutoSwitch });
      assert.equal(/data-exclusive-auto-switch/.test(page), n > 1);
      assert.equal(/data-exclusive-auto-switch[^>]*checked/.test(page), n > 1 && exclusiveAutoSwitch);
    }
  }
  const sample = { ...card, quota: [{ seconds: 604800, remaining: 99.999, resetAt: later }] };
  assert.match(exclusiveQuota(sample, now), /&gt;99.99%/);
  for (const q of [exclusiveQuota(sample, { now: () => now, inBand: () => true }),
    exclusiveQuota({ ...sample, quotaUpdatedAt: earlier, quotaValidUntil: earlier }, now)]) {
    assert.match(q, /待核验/);
    assert.doesNotMatch(q, /99.99%|100%/);
  }
});

test('a recent reading alone never certifies an assigned automatic candidate', () => {
  const assigned = { ...card, status: 'assigned', autoCandidate: false, quotaValidUntil: '',
    quotaUpdatedAt: new Date(now - 7200000).toISOString(), quota: [{ seconds: 604800, remaining: 88 }], lastQuota: [{ seconds: 604800, remaining: 88 }] };
  const untrusted = exclusivePortal([assigned], now);
  assert.match(untrusted, /figure is-old" data-key="本周"[^]*<span>88<[^]*2 小时前/, 'marked as old');
  assert.match(untrusted, /还没有读数/, 'never read');
  assert.doesNotMatch(untrusted, /额度用完/);
  const device = { id: 'd', exclusiveCurrentId: assigned.id, exclusiveAllExhausted: true };
  assert.doesNotMatch(exclusiveSelect(device, [assigned], now), /额度已用完|已耗尽/);
  const trusted = { ...assigned, autoCandidate: true, quotaValidUntil: new Date(now + 3000).toISOString() };
  assert.match(exclusivePortal([trusted], now), /<span>88<\/span><small>%/);
  assert.match(exclusivePortal([trusted], now + 3000), /is-old[^]*<span>88/);
});

test('a card that its owner signs in to shows its computers, and what went wrong', () => {
  const login = { id: 'l1', deviceName: 'Mac <b>', state: 'active', version: 3, createdAt: earlier, atExpiresAt: later };
  const row = (overrides = {}, snap = {}) => renderExclusiveAdmin({ tenants: [user], clientLogin: 'on', exclusiveAccounts: [{ ...card, ...overrides }], ...snap });
  const sold = { status: 'assigned', canAssign: false, tenantId: 'u' };
  const html = row({ ...sold, logins: [login, { ...login, id: 'l2', state: 'broken' }, { ...login, id: 'l3', state: 'ended' }] });
  assert.match(html, /data-exclusive="manage"[^>]*>2 台，1 台要重新登录/);
  assert.match(html, /data-exclusive="manage"[^]*?资料与登录[^]*data-exclusive="check"[^]*?刷新额度/);
  assert.doesNotMatch(row(sold), /刷新额度/, 'nothing can be read before somebody signs in');
  assert.match(row({ ...sold, serverLogin: 'active' }), /刷新额度/);
  assert.match(row(), /data-exclusive="assign"[^]*未登录过/);
  assert.doesNotMatch(row({ verifiedAt: earlier }), /未登录过/);
  const broken = row({ ...sold, status: 'fault', loginNote: 'OpenAI 不接受密码<br>' });
  assert.match(broken, /is-wrong">登录异常/);
  assert.match(broken, /要处理 1/);
  assert.match(broken, /OpenAI 不接受密码&lt;br&gt;/);
  assert.match(broken, /btn--primary btn--block" data-exclusive="manage"[^>]*>修改资料/);
  assert.match(row({ ...sold, endsAt: '' }), /已暂停计时/);

  const list = loginList({ logins: [login, { ...login, id: 'l2', atExpiresAt: earlier }, { ...login, id: 'l3', state: 'broken' },
    { ...login, id: 'l4', state: 'ended', endedAt: earlier, endReason: '服务到期', revokeStatus: 'accepted' }] }, now);
  assert.match(list, /Mac &lt;b&gt;/);
  assert.match(list, /续签 2 次/);
  assert.deepEqual(list.match(/data-login-act="\w+" data-login="\w+"/g), [
    'data-login-act="revoke" data-login="l1"', 'data-login-act="renew" data-login="l2"', 'data-login-act="revoke" data-login="l2"',
    'data-login-act="revoke" data-login="l3"']);
  assert.match(list, /服务到期 · 已撤销/);
  assert.doesNotMatch(list, /待核实/);
  assert.match(loginList({ logins: [{ ...login, unchecked: true }] }, now), /待核实/);
  assert.match(loginList({}), /还没有电脑登录过/);
  assert.equal(openLogins({ logins: [login, { ...login, state: 'ending' }] }).length, 1);
});

test('editing a card sends only what was typed', () => {
  const values = { password: '', seed: '', inbox: '', source: 'manual', plan: 'plus' };
  assert.match(editPayload(card, values).problem, /没有要保存的修改/);
  assert.deepEqual(editPayload({ ...card, status: 'fault' }, values), { body: {} }, 'saving alone clears a fault');
  assert.deepEqual(editPayload(card, { ...values, password: ' a b ', plan: 'pro' }).body, { password: ' a b ', plan: 'pro' });
  assert.deepEqual(editPayload(card, { ...values, source: 'link', inbox: ' https://mail.example.test/r ' }).body, { mailSource: 'link', inboxUrl: 'https://mail.example.test/r' });
  assert.deepEqual(editPayload({ ...card, hasInbox: true }, { ...values, source: 'manual', inbox: 'https://left.example.test' }).body, { mailSource: 'manual' });
  assert.match(editPayload({ ...card, mailSource: 'site' }, { ...values, source: 'site' }).problem, /没有要保存的修改/);
  assert.match(editPayload({ ...card, mailSource: 'site' }, { ...values, source: 'link' }).problem, /取信链接/);
  assert.match(editPayload(card, { ...values, seed: '123456' }).problem, /Base32/);
  assert.match(editPayload(card, { ...values, source: 'site', inbox: 'mail.example.test' }).problem, /https/);
  assert.match(editPayload(card, { ...values, days: '28' }).problem, /没有要保存的修改/);
  assert.deepEqual(editPayload(card, { ...values, days: ' 20 ' }).body, { validDays: 20 });
  for (const days of ['', '0', '29', '1.5', '-3', '1e1', '二十']) assert.match(editPayload(card, { ...values, days }).problem, /1 到 28/, days);
});

const sites = [{ id: 'one', name: '<b>样例站', method: 'proof' }, { id: 'visit', name: '样例二站', method: 'visit' }];
test('each website is a channel of its own', () => {
  assert.deepEqual(sourceOptions('one', sites).match(/value="[^"]*" selected|value="[^"]*"/g), ['value="link"', 'value="one" selected', 'value="visit"', 'value="site"', 'value="manual"']);
  assert.match(sourceOptions('one', sites), />&lt;b&gt;样例站</);
  assert.equal(sourceError('one', ''), '');
  assert.equal(proofSite('one', sites).name, '<b>样例站');
  for (const id of ['visit', 'manual', '']) assert.equal(proofSite(id, sites), undefined);
  const values = { password: '', seed: '', inbox: ' https://left.example.test ', source: 'one', plan: 'plus' };
  assert.deepEqual(editPayload(card, values).body, { mailSource: 'one' }, 'an address that the page does not show stays there');
  assert.match(editPayload({ ...card, mailSource: 'one' }, values).problem, /没有要保存的修改/);
  // Its website is gone: nothing is lost by saving something else, until another is chosen.
  const gone = { ...card, mailSource: 'manual', mailGone: true };
  assert.match(sourceOptions('', sites, true), /^<option value="" selected>已停用的网站</);
  assert.deepEqual(editPayload(gone, { ...values, source: '', password: 'x' }).body, { password: 'x' });
  assert.deepEqual(editPayload(gone, { ...values, source: 'manual' }).body, { mailSource: 'manual' });
  assert.match(renderExclusiveAdmin({ tenants: [user], exclusiveAccounts: [gone] }), /取码网站已停用[^]*取码网站已停用/);
  assert.doesNotMatch(renderExclusiveAdmin({ tenants: [user], exclusiveAccounts: [card] }), /取码/);
});

test('the next account starts with the channel of the last, unless that came with a link', (t) => {
  const kept = new Map();
  globalThis.localStorage = { getItem: k => kept.get(k) ?? null, setItem: (k, v) => kept.set(k, v) };
  t.after(() => { delete globalThis.localStorage; });
  assert.equal(lastSource(sites), 'manual');
  keepSource('one');
  assert.equal(lastSource(sites), 'one');
  assert.equal(lastSource([]), 'manual', 'the website is gone');
  keepSource('visit');
  assert.equal(lastSource(sites), 'visit');
  keepSource('one');
  keepSource('link');
  assert.equal(lastSource(sites), 'one');
  kept.set('accts-mail-source', 'pigeon');
  assert.equal(lastSource(sites), 'manual');
});

test('saving says what the website knows about the mailbox', async () => {
  const ask = answer => mailTrouble(async id => { assert.equal(id, 'e'); return answer(); }, 'e', email, '样例站');
  assert.equal(await ask(() => ({ matched: true })), '');
  assert.match(await ask(() => ({ matched: false })), /「样例站」没有取件记录/);
  assert.match(await ask(() => ({ matched: null })), /连不上/);
  assert.match(await ask(() => { throw new Error('x'); }), /连不上/);
});

test('what the website says after the session has ended is not shown to anybody', async (t) => {
  // Every element that the dialogs look for is there, and does nothing.
  const page = () => {
    const found = new Map();
    const element = () => Object.assign(new EventTarget(), { value: '', dataset: {}, style: {}, isConnected: true, classList: { add() {}, remove() {}, toggle() {} },
      querySelector: sel => find(sel), querySelectorAll: () => [], setAttribute() {}, removeAttribute() {}, append() {}, replaceChildren() {}, focus() {} });
    const find = sel => { if (!found.has(sel)) found.set(sel, element()); return found.get(sel); };
    find('#exclusive-unmatched').firstElementChild = element();
    return { find, element };
  };
  globalThis.window = { isSecureContext: true, location: { protocol: 'https:' } };
  t.after(() => { delete globalThis.window; delete globalThis.document; });
  t.mock.method(api, 'addExclusive', async () => ({ id: 'e' }));
  t.mock.method(api, 'editExclusive', async () => ({}));
  const account = { ...card, id: 'e', mailSource: 'manual' }, snap = { accountLoginFlows: true, clientLogin: 'on', mailWebsites: sites, exclusiveAccounts: [account], role: 'platform', tenants: [] };
  const tick = () => new Promise(done => setImmediate(done));
  async function save(kind, during) {
    const { find, element } = page(), told = [], asked = [];
    globalThis.document = { querySelector: find, createElement: element };
    find('#exclusive-unmatched').firstElementChild.append = row => told.push(row.textContent);
    let answer;
    t.mock.method(api, 'checkMailbox', (id, { signal }) => { asked.push(signal); return new Promise(done => { answer = done; }); });
    const workspace = new EventTarget(), view = createExclusiveAdmin({ workspace, snapshot: () => snap, openModal() {}, closeModal() {}, toast: text => told.push(text), refreshState: async () => {}, setModalLocked() {}, showList() {}, redraw() {} });
    if (kind === 'add') {
      view.add();
      find('#exclusive-line').value = `${email}----test-pass----JBSWY3DPEHPK3PXP`;
      find('#exclusive-days').value = '28';
      find('#exclusive-source').value = 'one';
    } else {
      const click = new Event('click');
      Object.defineProperty(click, 'target', { value: { closest: () => ({ dataset: { exclusive: 'manage', id: 'e' } }) } });
      workspace.dispatchEvent(click);
      find('#card-source').value = 'one';
      find('#card-days').value = '28';
      find('#card-plan').value = 'plus';
    }
    const saving = find(kind === 'add' ? '#exclusive-form' : '#card-edit').onsubmit({ preventDefault() {} });
    if (during === 'saving') view.reset();
    await saving;
    await tick();
    if (during === 'asking') view.reset();
    answer?.({ matched: false });
    await tick();
    return { told: told.filter(text => text.includes('没有取件记录')), asked };
  }
  for (const kind of ['add', 'edit']) {
    assert.equal((await save(kind)).told.length, 1, kind);
    const late = await save(kind, 'asking');
    assert.deepEqual([late.told.length, late.asked.length, late.asked[0].aborted], [0, 1, true], kind);
    const over = await save(kind, 'saving');
    assert.deepEqual([over.told.length, over.asked.length], [0, 0], `${kind}: the next session must not ask`);
  }
});

test('a note is one line, and alone it changes nothing else', () => {
  assert.equal(cleanNote(' 甲\r\n乙\n丙\t丁 '), '甲 乙 丙 丁');
  assert.equal(noteError('👍'.repeat(64) + ' '), '');
  assert.match(noteError('字'.repeat(65)), /最多 64/);
  assert.match(noteField('n', '"><b>'), /value="&quot;&gt;&lt;b&gt;"/);
  const values = { password: '', seed: '', inbox: '', source: 'manual', plan: 'plus' }, noted = { ...card, note: '老客户' };
  assert.deepEqual(editPayload(card, { ...values, note: ' 新\n客户 ' }).body, { note: '新 客户' });
  assert.deepEqual(editPayload(noted, { ...values, note: '' }).body, { note: '' }, 'it can be emptied');
  assert.match(editPayload(noted, { ...values, note: '老客户 ' }).problem, /没有要保存的修改/);
  assert.match(editPayload(card, { ...values, note: '' }).problem, /没有要保存的修改/);
  assert.match(editPayload(card, { ...values, note: '字'.repeat(65) }).problem, /最多 64/);
  assert.deepEqual(editPayload({ ...noted, status: 'fault' }, { ...values, note: '换了' }).body, { note: '换了' });
  assert.deepEqual(editPayload({ ...noted, status: 'fault' }, { ...values, note: '老客户' }).body, {}, 'saving alone still clears a fault');
});

test('a note is shown below the address and in the detail, and can be searched for', () => {
  const old = new Date(now - 7200000).toISOString(), note = '老客户 <img src=x>';
  const failed = { ...card, id: 'f', note, status: 'assigned', tenantId: 'u', serverLogin: 'active', quotaFailed: true, quotaError: '网络错误', quotaUpdatedAt: old, lastQuota: [{ seconds: 604800, remaining: 70 }] };
  const items = accountItems({ tenants: [user], exclusiveAccounts: [{ ...card, note }, failed, { ...card, id: 'none' }] }, { clock: now });
  const [good, bad, none] = items.map(i => accountList([i]));
  assert.match(good, /class="acc-note">老客户 &lt;img src=x&gt;</);
  assert.match(bad, /acc-note is-warn">读不到额度<span class="muted"> · 老客户 &lt;img/);
  assert.doesNotMatch(none, /acc-note/);
  assert.match(accountDetail(items[0], { clock: now }), /<span>备注<\/span><span>老客户 &lt;img src=x&gt;</);
  assert.doesNotMatch(accountDetail(items[2], { clock: now }), /备注/);
  assert.doesNotMatch(good + bad + accountDetail(items[0], { clock: now }), /<img/);
  assert.deepEqual(chooseAccounts(items, { search: '老客户' }, (text, words) => words.filter(Boolean).join(' ').includes(text)).map(i => i.id), ['e', 'f']);
  assert.doesNotMatch(exclusivePortal([{ ...card, note, status: 'assigned' }], now, user), /老客户/);
});

test('the portal marks computers that have to sign in first, and pauses a broken card', () => {
  const mine = { ...card, status: 'assigned', tenantId: 'u' };
  const device = { id: 'd', status: 'active', signsIn: true, exclusiveNeedsLogin: [mine.id] };
  assert.match(exclusiveSelect(device, [mine], now), /value="e" disabled>[^<]*Plus · 本机未登录[^]*点「一键上号」/);
  assert.match(exclusiveSelect({ ...device, signsIn: false }, [mine], now), /value="e" disabled>[^<]*Plus · 需更新客户端[^]*需要更新/);
  assert.doesNotMatch(exclusiveSelect({ ...device, exclusiveNeedsLogin: undefined }, [mine], now), /一键上号|未登录/);
  const broken = { ...mine, id: 'broken', status: 'fault', endsAt: '' };
  // Correcting the card does not start its clock. The next sign-in does.
  const corrected = { ...broken, id: 'corrected', status: 'assigned' };
  assert.deepEqual(exclusiveForUser({ exclusiveAccounts: [broken, corrected, { ...broken, status: 'expired' }] }, 'u', now), [broken, corrected]);
  assert.match(exclusivePortal([corrected], now, user), /已暂停计时[^]*在电脑上登录后继续/);
  const html = exclusivePortal([broken], now, user);
  assert.match(html, /账号异常[^]*请联系管理员处理/);
  assert.match(html, /已暂停计时/);
  assert.doesNotMatch(html, /<time/);
});

test('whoever has trouble with an account can report it from the first page', () => {
  const mine = { ...card, status: 'assigned', tenantId: 'u' };
  const order = { id: 'o', status: 'active', plan: 'plus', effect: 'exclusive', cardId: mine.id, endsAt: later };
  const market = { shop: { products: [{ effect: 'exclusive_renew', plan: 'plus', price: 11800 }] }, orders: [order] };
  const page = (over, m = market) => exclusivePortal([{ ...mine, ...over }], now, user, false, [], m);
  assert.match(page({}), /data-home-renew="o">续费 ¥118</);
  assert.doesNotMatch(page({}), /申请售后/);
  const old = new Date(now - 2 * 3600000).toISOString();
  for (const over of [{ status: 'fault', endsAt: '' }, { status: 'needs_relogin' }, { quotaError: '读取失败', quotaFailed: true, quotaUpdatedAt: old }]) {
    assert.match(page(over), /data-home-help="o">申请售后/);
    assert.doesNotMatch(page(over), /data-home-renew/);
  }
  assert.equal(trouble({ ...mine, quotaError: '读取失败', quotaFailed: true, quotaUpdatedAt: new Date(now - 60000).toISOString() }, now), '', 'one failed reading is nothing yet');
  assert.equal(trouble({ ...mine, quotaError: '读取失败', quotaUpdatedAt: old }, now), '', 'the computer is off, nobody goes on trying');
  const lost = { ...mine, signinLost: true, quotaFailed: true, quotaUpdatedAt: old }, pc = { id: 'd', name: 'Mac', status: 'active', signsIn: true, exclusiveCurrentId: '', exclusiveNeedsLogin: [mine.id] };
  assert.equal(trouble(lost, now), '', 'signing in again helps, no complaint is needed');
  const top = exclusivePortal([{ ...mine, id: 'fresh' }, lost], now, user, false, [pc]);
  assert.match(top, /<h1>example@example.test<[^]*is-wrong">登录失效，先在这台电脑上「一键上号」<[^]*其他账号/, 'the server takes the choice of the computer away');
  assert.doesNotMatch(top, /选一个账号/);
  assert.match(exclusivePortal([mine], now, user, false, [pc]), /选一个账号/, 'nothing is lost');
  assert.match(exclusivePortal([mine, { ...lost, id: 'two' }], now, user, false, [{ ...pc, exclusiveCurrentId: mine.id, exclusiveNeedsLogin: ['two'] }]), /is-wrong">登录失效<[^]*row-why">先在这台电脑上「一键上号」</);
  assert.doesNotMatch(exclusivePortal([mine], now, user, false, [pc]), /登录失效/, 'never signed in');
  const [item] = accountItems({ exclusiveAccounts: [{ ...lost, status: 'assigned', canAssign: false }] }, { clock: now });
  assert.equal(item.wrong, '登录失效');
  assert.match(accountList([item]), /要处理 1[^]*登录失效[^]*data-exclusive="manage"[^>]*>资料与登录</);
  const [served] = accountItems({ exclusiveAccounts: [{ ...lost, status: 'assigned', canAssign: false, serverLogin: 'broken' }] }, { clock: now });
  assert.match(accountList([served]), /登录失效[^]*data-exclusive="manage"[^>]*>资料与登录</);
  assert.doesNotMatch(accountList([served]), /authorize/, 'the server refuses that for a delivered account');
  const asked = { ...market, orders: [{ ...order, help: '登录不了' }] };
  assert.match(page({ status: 'fault' }, asked), /售后处理中/);
  assert.doesNotMatch(page({ status: 'fault' }, asked), /data-home-help/);
  assert.match(page({ status: 'fault' }, null), /请联系管理员处理/, 'without an order there is nothing to complain about');
  const renewed = { ...market, orders: [{ ...order, renewalId: 'r' }] };
  assert.match(page({}, renewed), /已续费/);
  assert.doesNotMatch(page({}, renewed), /data-home-renew/);
  assert.equal(cardWindows({ ...mine, planType: 'pro' }, now).length, 1);
});

test('the last reading stays in view, marked as old, until its window is reset', () => {
  const read = new Date(now - 2 * 3600000).toISOString(), ahead = new Date(now + 86400000).toISOString();
  const a = { ...card, status: 'assigned', canAssign: false, quota: [], quotaValidUntil: '', quotaUpdatedAt: read,
    lastQuota: [{ seconds: 18000, remaining: 70, resetAt: later }, { seconds: 604800, remaining: 41, resetAt: ahead }] };
  const cells = (over = {}, at = now) => accountList(accountItems({ exclusiveAccounts: [{ ...a, ...over }] }, { clock: at })).split('<td').slice(4, 6);
  let [five, week] = cells();
  assert.match(five, /mini is-old[^]*70%<span class="mini__age"> · 2 小时前</);
  assert.match(week, />41%<span class="mini__age"> · 2 小时前</);
  [five, week] = cells({ quotaError: '额度已重置' }, Date.parse(later));
  assert.match(five, />已重置<[^]*value="0"/, 'what was left before the reset says nothing now');
  assert.doesNotMatch(five, /70/);
  assert.match(week, />41%<span class="mini__age"> · 3 小时前</, 'the other window goes on');
  assert.match(cells({ endsAt: ahead, lastQuota: [{ seconds: 18000, remaining: 70 }] }, now + 3 * 3600000)[0], />已重置</, 'no window outlives its length');
  assert.ok(cells({ lastQuota: undefined, quotaUpdatedAt: '' }).every(c => />—</.test(c)));
  const [reset] = accountItems({ exclusiveAccounts: [{ ...a, serverLogin: 'active', quotaError: '额度已重置' }] }, { clock: now });
  assert.equal(reset.wrong, '', 'a computer that is off is no trouble');
  const [failed] = accountItems({ exclusiveAccounts: [{ ...a, serverLogin: 'active', quotaError: '网络错误', quotaFailed: true }] }, { clock: now });
  assert.equal(failed.wrong, '读不到额度');
  assert.match(accountList([failed]), /要处理 1[^]*acc-note is-warn">读不到额度<[^]*70%<span[^>]*> · 2 小时前/);
  assert.match(accountDetail(failed, { clock: now }), /读不到额度[^]*网络错误[^]*重试[^]*70%<[^]*读取，2 小时前<\/div>/);
  assert.equal(exclusiveExhausted({ ...a, autoCandidate: false }, now), false, 'an old reading decides nothing');
});

test('an old reading of a pool account is marked, too', () => {
  const quota = { hasPrimaryWindow: true, primaryWindowSeconds: 18000, primaryUsedPercent: 30, primaryResetAt: later };
  const [w] = poolWindows({ quota, quotaUpdatedAt: new Date(now - 44 * 60000).toISOString() }, now);
  assert.deepEqual([w.remaining, w.old], [70, undefined]);
  const read = new Date(now - 50 * 60000).toISOString();
  assert.deepEqual(poolWindows({ quota, quotaUpdatedAt: read }, now)[0].old, { remaining: 70, age: '50 分钟前' });
  assert.equal(poolWindows({ quota, quotaUpdatedAt: read }, Date.parse(later))[0].old.remaining, null);
});

test('a term that is over says so', () => {
  const [item] = accountItems({ exclusiveAccounts: [{ ...card, status: 'fault', endsAt: earlier }] }, { clock: now });
  assert.equal(item.term, '已到期');
  assert.equal(remains(earlier, now), '已到期');
  assert.equal(remains(later, { now: () => now, inBand: () => true }), '还剩 1 小时');
  assert.equal(remains(later, now, '', '后到期'), '1 小时后到期');
});

test('an expired account can go into a pool, and says once that it expired', () => {
  const over = { ...card, status: 'expired', tenantId: 'u', endsAt: earlier, canAssign: false };
  const html = item => accountList([item]) + '|' + accountDetail(item, { clock: now });
  const [item, kept] = accountItems({ tenants: [{ id: 'u', name: '甲' }], exclusiveAccounts: [{ ...over, canMove: true }, over] }, { clock: now });
  const [list, detail] = html(item).split('|');
  assert.equal(list.match(/已到期/g).length, 1);
  assert.equal(detail.match(/已到期/g).length, 1);
  for (const part of [list, detail]) assert.match(part, new RegExp(`data-exclusive="move" data-id="${card.id}"[^>]*>转入号池<`));
  assert.match(list, /正常 1/, 'it is no fault');
  // In after-sales, or known to be gone: the server does not offer it.
  assert.doesNotMatch(html(kept), /转入号池/);
  for (const status of ['assigned', 'fault', 'ready', 'pending']) {
    const [other] = accountItems({ exclusiveAccounts: [{ ...card, status }] }, { clock: now });
    assert.doesNotMatch(html(other), /转入号池/, status);
  }
});

test('the sign-in switch says when nobody could take part', () => {
  assert.match(loginModeNote({ insiders: 0 }, 'test'), /先在用户管理里打开/);
  assert.match(loginModeNote({ insiders: 2 }, 'test'), /重新授权/);
  assert.match(loginModeNote({ insiders: 0 }, 'on'), /重新授权/);
});

test('one list holds sold and pooled accounts, trouble first, and can be narrowed', () => {
  const old = new Date(now - 7200000).toISOString();
  const pool = { id: 'p1', email: 'pool@example.test', label: '号池 <A>', planType: 'pro', mode: 'shared', dispatchMode: 'share', refreshOwner: 'server', hasRefreshToken: true, activeUsers: 2, activeGrants: 3, poolIds: ['x'], generation: 4, atExpiresAt: new Date(now + 9 * 86400000).toISOString(),
    quota: { hasPrimaryWindow: true, primaryWindowSeconds: 18000, primaryUsedPercent: 75, primaryResetAt: later, hasSecondaryWindow: true, secondaryWindowSeconds: 604800, secondaryUsedPercent: 60, secondaryResetAt: later } };
  const snap = { tenants: [user], devices: [], pools: [{ id: 'x', name: '主力池' }], accounts: [pool, { ...pool, id: 'p2', email: 'b@example.test', mode: 'needs_relogin' }, { ...pool, id: 'p3', email: 'c@example.test', atExpiresAt: later }],
    exclusiveAccounts: [{ ...card, status: 'assigned', canAssign: false, tenantId: 'u' }, { ...card, id: 'unread', status: 'assigned', canAssign: false, tenantId: 'u', serverLogin: 'active', quotaError: '网络错误', quotaFailed: true, quotaUpdatedAt: old }] };
  const items = accountItems(snap, { clock: now }), by = Object.fromEntries(items.map(i => [i.id, i]));
  assert.deepEqual([by.p1.wrong, by.p2.wrong, by.p3.wrong, by.e.wrong, by.unread.wrong], ['', '登录失效', '登录快过期', '', '读不到额度']);
  assert.deepEqual(by.p1.windows.map(w => w.remaining), [25, 40], 'what is left, as for sold accounts');
  assert.equal(by.p1.who, '主力池，2 人 3 台在用');
  const all = (text, words) => words.filter(Boolean).join(' ').includes(text);
  const ids = opts => chooseAccounts(items, opts, all).map(i => i.id);
  assert.deepEqual(ids({ filter: 'alert' }), ['unread', 'p2', 'p3']);
  assert.deepEqual(ids({ scope: 'pool' }), ['p1', 'p2', 'p3']);
  assert.deepEqual(ids({ scope: 'exclusive', filter: 'assigned' }), ['e', 'unread']);
  assert.deepEqual(ids({ search: '主力池', sort: 'expiry' }), ['p3', 'p1', 'p2']);
  const html = accountList(items, by.p1.key);
  assert.ok(html.indexOf('要处理 3') < html.indexOf('正常 2'));
  assert.equal(html.match(/is-chosen/g).length, 1);
  assert.doesNotMatch(html, /<A>|data-acc-del|代际|L2/, 'nothing dangerous and no jargon in a row');
  const pane = accountDetail(by.p1, { clock: now });
  for (const name of ['acc-usage', 'acc-probe', 'acc-refresh', 'acc-edit', 'budget-account', 'acc-del']) assert.match(pane, new RegExp(`data-${name}="p1"`), name);
  assert.doesNotMatch(pane, /data-acc-lost/);
  assert.match(accountDetail({ ...by.p1, raw: { ...pool, mode: 'leased' } }, { clock: now }), /data-acc-lost="p1"/);
  assert.match(accountDetail(by.p2, { clock: now }), /btn--primary[^>]*data-acc-reauth="p2"/);
});

test('a lone pool window stays in its own column, including a weekly primary', () => {
  for (const seconds of [18000, 604800]) {
    const quota = { hasPrimaryWindow: true, primaryUsedPercent: 25, primaryWindowSeconds: seconds, primaryResetAt: later };
    const items = accountItems({ accounts: [{ id: 'p', label: '测试', quota }] }, { clock: now });
    const cells = accountList(items).split('<td');
    assert.match(cells[seconds === 18000 ? 4 : 5], /75%/);
    assert.doesNotMatch(cells[seconds === 18000 ? 5 : 4], /75%/);
  }
});

test('checking a card suspends assignment and editing in both the list and detail', () => {
  const checks = new Map([[card.id, true]]);
  const [item] = accountItems({ exclusiveAccounts: [{ ...card, serverLogin: true }] }, { clock: now, checks });
  const page = accountList([item]) + accountDetail(item, { clock: now, checks });
  const held = page.match(/<button[^>]*data-exclusive="(?:assign|manage)"[^>]*>/g);
  assert.equal(held.length, 4);
  assert.ok(held.every(tag => / disabled>$/.test(tag)));
  assert.match(page, /读取中/);
  assert.match(page, /data-acc-del=/);
});

test('exclusive forecast appears once, only by a live reading in the hero and detail', async () => {
  const { quotaChart } = await import('../admin/quota-chart.js');
  const time = new Date(2026, 11, 7, 20).getTime(), iso = minutes => new Date(time + minutes * 60000).toISOString();
  const quota = [{ seconds: 18000, remaining: 18, resetAt: iso(150) }, { seconds: 604800, remaining: 64, resetAt: iso(7200) }];
  const quotaForecast = { seconds: 18000, validUntil: iso(15), emptyAt: iso(60) };
  const mine = { ...card, status: 'assigned', canAssign: false, autoCandidate: true, endsAt: iso(12000),
    quotaUpdatedAt: iso(0), quotaValidUntil: iso(45), quota, quotaForecast };
  const home = (over = {}, clock = time) => exclusivePortal([{ ...mine, ...over }], clock);
  const [item] = accountItems({ exclusiveAccounts: [mine] }, { clock: time });
  const chart = ({ windows }) => quotaChart({ now: time / 1000, windows: windows.map(w => ({ ...w, rows: [] })) });
  for (const html of [home(), accountDetail(item, { clock: time }), accountDetail(item, { clock: time, chart })]) {
    assert.match(html, /今晚 9 点左右用完/);
    assert.equal(html.split('照现在的速度').length, 2);
  }
  assert.doesNotMatch(accountList([item]), /照现在的速度/);
  for (const over of [{ quotaForecast: undefined }, { quotaError: '失败' }, { quotaValidUntil: iso(0) }, { autoCandidate: false },
    { signinLost: true }, { quota: [{ ...quota[0], remaining: 0 }, quota[1]] }, { quota: [quota[0], { ...quota[1], resetAt: iso(-1) }] },
    { quotaForecast: { ...quotaForecast, emptyAt: iso(151) } }, { quotaForecast: { ...quotaForecast, emptyAt: 'unknown' } },
    { endsAt: iso(55) }]) assert.doesNotMatch(home(over), /照现在的速度/);
  assert.doesNotMatch(home({}, time + 900000), /照现在的速度/);
  assert.equal(cardWindows(mine, { now: () => time, inBand: t => t === time + 900000 })[0].forecast, undefined);
  const weekly = minutes => home({ planType: 'pro', quota: [quota[1]], quotaForecast: { ...quotaForecast, seconds: 604800, emptyAt: iso(minutes) } });
  assert.match(weekly(30), /半小时内用完/);
  assert.match(weekly(1440), /明晚用完/);
  assert.match(weekly(1441), /周二用完/);
  assert.match(weekly(2880), /周三用完/);
  assert.match(weekly(2881), /撑不到周六重置/);
});

test('both directions of the visibility change are separate from profile corrections', () => {
  const values = { password: '', seed: '', source: 'manual', inbox: '' };
  for (const hideInfo of [false, true]) {
    assert.deepEqual(editPayload({ status: 'fault', hideInfo: !hideInfo }, { ...values, hideInfo }).body, { hideInfo });
    assert.ok(editPayload({ status: 'assigned', hideInfo }, { ...values, hideInfo }).problem);
  }
});
