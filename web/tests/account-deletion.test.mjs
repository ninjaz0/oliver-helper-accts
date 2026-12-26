import assert from 'node:assert/strict';
import { test } from 'node:test';
import { createDeletionAdmin, deletionHistory, deletionPreview } from '../admin/account-deletion.js';
import { api, APIError } from '../api.js';
import { renderBudget } from '../budgets.js';

const device = { id: 'computer', name: '<svg onload=bad>', grantId: 'g', status: 'active', cleanup: 'unconfirmed' };
const preview = {
  id: 'a', email: 'retired@example.test', label: '<img src=x>', planType: 'plus', kind: 'share',
  users: [{ name: '甲', accessMode: 'single', bound: true, devices: [device] }],
  pools: [{ name: '测试池', noAvailable: true }], budgets: [{ id: 'r' }], pendingRequests: ['request'],
  impactVersion: 'first',
};
const now = Date.parse('2026-12-01T12:00:00Z');

test('preview distinguishes stop, standby, empty pools, never delivered and unexpired cards', () => {
  const html = deletionPreview(preview);
  assert.match(html, /1 位用户 · 1 台设备/);
  assert.match(html, /固定账号将变为未指定/);
  assert.match(html, /不会自动换号/);
  assert.match(html, /测试池 删除后暂无可用账号/);
  assert.match(html, /结束换号申请 · 1/);
  assert.match(html, /转为只读 · 1/);
  assert.doesNotMatch(deletionPreview({ ...preview, revokeAvailable: false }), /id="deletion-revoke"/);
  assert.match(html, /id="deletion-revoke" type="checkbox" checked/);
  assert.doesNotMatch(html, /<(?:img|svg)\b/);
  const standby = deletionPreview({ ...preview, users: [{ name: '乙', devices: [{ ...device, status: 'standby' }] }] });
  assert.match(standby, /1 条待命授权/);
  assert.doesNotMatch(standby, /停止托管/);
  const card = { ...preview, kind: 'exclusive', serviceEndsAt: new Date(now + 86400000).toISOString(),
    passwordViewedAt: new Date(now - 90000).toISOString() };
  const exclusive = deletionPreview(card, { revokeUpstream: false, reason: '"><iframe>', changed: true, now });
  assert.match(exclusive, /服务尚未到期/);
  assert.match(exclusive, /剩 24 小时/);
  assert.match(exclusive, /请更改密码/);
  assert.match(exclusive, /影响范围已变化/);
  assert.doesNotMatch(exclusive, /<iframe| checked/);
  assert.doesNotMatch(deletionPreview(card, { now: now + 86400000 }), /服务尚未到期/);
  const sold = { ...card, order: { id: 'o', name: 'Plus' } };
  assert.match(deletionPreview(sold, { now }), /不处理，订单直接结束/);
  assert.match(deletionPreview(sold, { now }), /换上新账号后自动继续/);
  assert.match(deletionPreview({ ...sold, order: { ...sold.order, renewalId: 'r' } }, { now }), /续费一起取消并全额退回.*马上换上续费的新账号/s);
  assert.match(deletionPreview({ ...preview, kind: 'lease', mode: 'leased' }), /租约立即关闭/);
  assert.doesNotMatch(deletionPreview({ ...preview, kind: 'lease', mode: 'shared' }), /租约立即关闭/);
});

test('history separates an accepted request from device evidence, escapes admin data and paginates', () => {
  const record = { ...preview, actor: 'platform:u', reason: '<b>私密</b>', deletedAt: new Date(now).toISOString() };
  const records = ['accepted', 'pending', 'retry', 'failed', 'unavailable', 'skipped'].map((revokeStatus, i) => ({
    ...record, revokeStatus, id: 'a' + i,
    users: [{ name: '乙', devices: [{ ...device, cleanup: ['returned', 'unconfirmed', 'revoked', 'awaiting_return', 'not_sent'][i] }] }],
  }));
  const html = deletionHistory({ records, total: 31 }, 25, [{ id: 'u', name: '管理员<甲>' }]);
  for (const text of ['撤销请求已被接受', '等待撤销', '撤销重试中', '撤销未成功', '无可撤销的登录', '未请求撤销',
    '已收到清理回执', '未确认清理', '设备已撤销', '等待归还', '未记录下发', '管理员&lt;甲&gt;', '26–31 / 31']) {
    assert.ok(html.includes(text), text);
  }
  assert.match(html, /disabled>下一页/);
  assert.doesNotMatch(html, /<b>|<svg|<img|<甲>|已失效|已清理/);
  assert.doesNotMatch(renderBudget({ id: 'x', scope: 'account', state: 'off', deleted: true }, { edit: true }), /data-budget-edit/);
});

test('changed impact reloads for a second confirmation, preserves choices, and suppresses duplicate submits', async t => {
  const prior = globalThis.document;
  let elements = new Map();
  let locked = false;
  let closes = 0;
  let refreshed = 0;
  let loads = 0;
  const writes = [];
  const $ = selector => elements.get(selector);
  globalThis.document = { querySelector: $ };
  t.after(() => { globalThis.document = prior; });
  const ui = createDeletionAdmin({
    snapshot: () => ({}),
    openModal(_title, body, footer) {
      for (const element of elements.values()) element.isConnected = false;
      elements = new Map(Array.from((body + footer).matchAll(/id="([^"]+)"/g), ([, id]) => ['#' + id,
        { dataset: {}, disabled: false, isConnected: true, focus() {}, checked: /checkbox" checked/.test(body), value: '' }]));
    },
    closeModal: () => { closes++; }, setModalLocked: value => { locked = value; }, toast() {},
    refreshState: () => { refreshed++; },
  });
  t.mock.method(api, 'previewAccountDeletion', async id => ({ ...preview, id, impactVersion: 'v' + ++loads }));
  t.mock.method(api, 'confirmAccountDeletion', async (id, data) => {
    writes.push({ id, ...data });
    if (writes.length === 1) throw new APIError('changed', 409);
    return { ...preview, revokeStatus: 'skipped' };
  });
  await ui.open('a');
  $('#deletion-reason').value = '  结束使用  ';
  $('#deletion-revoke').checked = false;
  const oldSubmit = $('#deletion-confirm');
  const request = oldSubmit.onclick();
  assert.ok(locked);
  assert.ok(oldSubmit.disabled);
  await oldSubmit.onclick();
  await request;
  assert.equal(loads, 2);
  assert.equal(writes.length, 1);
  assert.equal(closes, 0);
  assert.equal(locked, false);
  assert.equal($('#deletion-revoke').checked, false);
  assert.deepEqual(writes[0], { id: 'a', impactVersion: 'v1', reason: '结束使用', revokeUpstream: false });
  await oldSubmit.onclick();
  await $('#deletion-confirm').onclick();
  assert.equal(writes.length, 2);
  assert.equal(writes[1].impactVersion, 'v2');
  assert.equal(closes, 1);
  assert.equal(refreshed, 1);
});

test('deletion history pagination is not overwritten by a concurrent auto-refresh', async (t) => {
  const calls = [];
  const pending = [];
  t.mock.method(api, 'accountDeletions', async (params) => {
    calls.push(params);
    return new Promise((resolve) => pending.push({ params, resolve }));
  });
  const ui = createDeletionAdmin({
    snapshot: () => ({ tenants: [] }),
    openModal() {}, closeModal() {}, setModalLocked() {}, toast() {},
    async refreshState() {},
  });
  const slot = {
    isConnected: true, hidden: false, firstElementChild: null,
    dataset: { offset: '0' }, innerHTML: '', ariaBusy: 'false',
    querySelectorAll: () => [],
  };
  const page2 = ui.history(slot, false, 25);
  // Auto-refresh poll fires with no explicit offset while page 2 is still loading.
  const poll = ui.history(slot, false);
  assert.equal(calls.length, 1);
  assert.equal(calls[0].offset, 25);
  pending[0].resolve({ records: [{ id: 'acc_26', kind: 'share', label: 'A', deletedAt: '2026-12-22T00:00:00Z', revokeStatus: 'accepted', users: [], pools: [], pendingRequests: [], budgets: [] }], total: 26, attention: 0 });
  await Promise.all([page2, poll]);
  assert.equal(slot.dataset.offset, 25);
  // Leaving and re-entering the deleted view resets pagination back to offset 0.
  ui.reset(slot);
  const backToFirst = ui.history(slot, false);
  assert.equal(calls.length, 2);
  assert.equal(calls[1].offset, 0);
  pending[1].resolve({ records: [], total: 0, attention: 0 });
  await backToFirst;
  assert.equal(slot.dataset.offset, 0);
});

test('an account that went into a pool shows where, whose it was and for how long', () => {
  const p = { ...preview, id: 'exc', kind: 'exclusive', actor: 'platform', deletedAt: new Date(now).toISOString(), ownerId: 'u', users: [{ tenantId: 'u', name: '林<青>', devices: [] }],
    movedTo: { accountId: 'acc', poolId: 'p', poolName: '主<池>' }, serviceStartedAt: '2025-10-03T04:00:00Z', serviceEndsAt: '2025-10-31T04:00:00Z', revokeStatus: 'accepted' };
  const page = over => deletionHistory({ records: [{ ...p, ...over }], total: 1 }, 0, []);
  assert.match(page(), /badge--neutral">已转入号池<[^]*转入 · 主&lt;池&gt;<[^]*用户 · 林&lt;青&gt;<[^]*服务期 · 2025 年 10 月 3 日 至 2025 年 10 月 31 日</);
  assert.doesNotMatch(page(), /原因|删除时的影响|设备回执|<池>|<青>/);
  assert.match(page({ ownerId: '', users: [], serviceStartedAt: '' }), /服务期 · 到 2025 年 10 月 31 日/);
  assert.match(page({ revokeStatus: 'failed' }), /撤销未成功[^]*重新登录这个账号/);
});
