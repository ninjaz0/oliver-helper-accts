import { test } from 'node:test';
import assert from 'node:assert/strict';
import { validateGrantDraft, grantCounts, buildActionConfirm, interpretDeliveryOutcome, renderGrantTerm } from '../grants.js';

const account = { id: 'a', mode: 'idle', dispatchMode: 'share', refreshOwner: 'server' };
const device = { id: 'dev_ab12', name: 'Mac', status: 'active', tenantId: 't', online: false };
const draft = { accountId: 'a', deviceId: device.id, devices: [device], accounts: [account], minutes: '60' };
const grant = { id: 'g', accountId: 'a', deviceId: device.id, status: 'active', kind: 'share' };
const lease = { ...grant, kind: 'lease', status: 'returning', accountLabel: '工作号' };

test('custom minutes are required integers, following expiry never sends minutes', () => {
  for (const minutes of ['', null, undefined, ' ', true, -1, 0, 43201, '1e2', '1.5', '10min']) {
    const result = validateGrantDraft({ ...draft, minutes });
    assert.ok(!result.ok && result.errors.minutes && !result.payload);
  }
  for (const minutes of [1, '43200']) {
    assert.equal(validateGrantDraft({ ...draft, minutes }).payload.minutes, +minutes);
  }
  const follow = { ...draft, minutes: '', followPoolExpiry: true };
  assert.deepEqual(validateGrantDraft(follow).payload, { accountId: 'a', deviceId: device.id, kind: 'share', followPoolExpiry: true });
  assert.ok(!validateGrantDraft({ ...follow, covered: false }).ok);
  assert.match(renderGrantTerm({ covered: false }), /fieldset.*legend.*有效期/s);
});

test('eligibility, health, ownership and dispatch mode are enforced without replacing stale choices', () => {
  const denied = { canGrant: false, canSwapOut: true, reason: '已用尽' };
  for (const eligibility of [{ a: denied }, new Map([['a', denied]])]) {
    assert.equal(validateGrantDraft({ ...draft, eligibility }).errors.accountId, '已用尽');
  }
  assert.equal(validateGrantDraft({ ...draft, eligibility: {} }).ok, false);
  for (const healthStatus of ['banned', 'auth_invalid']) {
    const result = validateGrantDraft({ ...draft, accounts: [{ ...account, healthStatus }], eligibility: { a: { canGrant: true } } });
    assert.ok(result.accountOptions[0].disabled && result.errors.accountId);
  }
  assert.ok(!validateGrantDraft({ ...draft, accountId: 'gone' }).payload);
  assert.ok(!validateGrantDraft({ ...draft, kind: 'lease' }).payload);
  assert.ok(!validateGrantDraft({ ...draft, tenantId: 'other' }).payload);
  assert.match(validateGrantDraft({ ...draft, devices: [] }).errors.deviceId, /接入/);
});

test('open pairs, returning leases, standby and lease demotion follow store semantics', () => {
  const grants = ['active', 'standby', 'returning', 'revoked'].map(status => ({ ...grant, status }));
  assert.deepEqual(grantCounts(grants), { active: 1, standby: 1, returning: 1, total: 3 });
  for (const g of grants) {
    assert.equal(validateGrantDraft({ ...draft, grants: [g] }).ok, g.status === 'revoked');
  }
  const leaseDraft = { ...draft, accounts: [{ ...account, dispatchMode: 'lease', hasRefreshToken: true }] };
  const other = { ...lease, accountId: 'other' };
  assert.match(validateGrantDraft({ ...leaseDraft, grants: [other] }).errors.deviceId, /先归还/);
  const rental = { ...grant, accountId: 'other', rental: true };
  assert.match(validateGrantDraft({ ...leaseDraft, grants: [rental] }).errors.deviceId, /租用其他账号/);
  assert.equal(validateGrantDraft({ ...draft, accountId: account.id, grants: [rental] }).ok, true);
  assert.equal(buildActionConfirm('release', rental).title, '收回租用');
  assert.match(validateGrantDraft({ ...draft, grants: [other] }).hint, /待命/);
  assert.match(validateGrantDraft({ ...leaseDraft, grants: [{ ...grant, accountId: 'other' }] }).hint, /转为待命/);
});

test('confirmation names affected object, status and offline cleanup without suggesting standby wipes', () => {
  const standby = buildActionConfirm('release', { ...grant, status: 'standby' }, { devices: [device] });
  assert.match(standby.message, /dev_ab12.*待命.*仅移除备用授权，不影响当前登录/s);
  assert.doesNotMatch(standby.message, /清理/);
  assert.equal(standby.expectedStatus, 'standby');
  const revoke = buildActionConfirm('revokeDevice', device, { grants: [lease] });
  assert.match(revoke.message, /立即吊销.*离线.*上线.*工作号.*lease_lost.*重新登录/s);
  assert.match(buildActionConfirm('release', lease).message, /登记归还.*等待设备.*离线/s);
  assert.match(buildActionConfirm('release', lease, { force: true }).message, /强制收回.*lease_lost/s);
});

test('delivery distinguishes committed, queued, standby, offline and preparation failure', () => {
  const message = resp => interpretDeliveryOutcome(resp).message;
  assert.match(message({ status: 'standby', pushed: true }), /待命/);
  assert.match(message({ status: 'returning', delivered: true }), /等待设备完成归还.*已排队/);
  assert.match(message({ status: 'returning', delivered: false }), /未入队/);
  assert.match(message({ status: 'returning' }), /投递状态未知/);
  assert.match(message({ deliveryState: 'queue_full' }), /未入队/);
  assert.match(message({ deliveryState: 'offline' }), /离线/);
  assert.match(message({ deliveryState: 'prep_failed' }), /已落库.*准备失败.*刷新核对.*勿重复提交/);
});
