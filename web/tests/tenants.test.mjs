import assert from 'node:assert/strict';
import { test } from 'node:test';
import { migrationWarnings, preserveHiddenSettings, validateTenant, initialUserKind, tenantFields, tenantModePayload, userModeLabel } from '../admin/tenants.js';
import { accessModeLabel, accountModeMeta, accountUse, dispatchModeMeta, grantKindMeta } from '../format.js';

test('new users default to personal, old users without userKind retain their pool mode', () => {
  assert.equal(initialUserKind(), 'exclusive');
  assert.equal(initialUserKind({ accessMode: 'single' }), 'pool');
  assert.equal(initialUserKind({ userKind: 'exclusive' }), 'exclusive');
  assert.equal(accessModeLabel('pool_free', 'exclusive'), '个人独享');
  assert.equal(accessModeLabel('single'), '固定单账号（旧）');
  assert.equal(userModeLabel({ accessMode: 'pool_free' }), '自选号池');
  assert.equal(userModeLabel({ accessMode: 'pool_managed', userKind: 'pool' }), '托管号池');
  assert.equal(userModeLabel({ userKind: 'exclusive' }), '个人独享 · 0 个账号 · 自动换号 关');
  assert.equal(userModeLabel({ userKind: 'exclusive', exclusiveAutoSwitch: true }, 2), '个人独享 · 2 个账号 · 自动换号 开');
  assert.equal(accountModeMeta('leased').label, '租用中');
  assert.equal(dispatchModeMeta('lease').label, '单设备租用');
  assert.equal(accountModeMeta(accountUse({ mode: 'shared', dispatchMode: 'lease' })).label, '租用中');
  assert.equal(accountModeMeta(accountUse({ mode: 'shared', dispatchMode: 'share' })).label, '共享中');
  assert.equal(grantKindMeta({ kind: 'lease' }).label, '单设备租用');
  assert.equal(grantKindMeta({ kind: 'share', rental: true }).label, '单设备租用');
  assert.equal(grantKindMeta({ kind: 'share' }).label, '共享');
});

test('personal mode hides pool fields and drops any previously selected bindings, single account and swap policy', () => {
  const values = { pools: [{ poolId: 'p' }], singleAccountId: 'a', swapPolicy: 'auto', exclusiveAutoSwitch: true };
  for (const mode of ['single', 'pool_free', 'pool_managed']) {
    assert.deepEqual(tenantFields('exclusive', mode), {
      exclusive: true, pool: false, single: false, bindings: false, managed: false,
    });
    assert.deepEqual(tenantModePayload('exclusive', mode, values), {
      userKind: 'exclusive', exclusiveAutoSwitch: true, accessMode: 'pool_free', pools: [], singleAccountId: '',
    });
    const fields = tenantFields('pool', mode);
    assert.equal(fields.exclusive, false);
    assert.equal(fields.pool, true);
    assert.equal(fields.single, mode === 'single');
    assert.equal(fields.bindings, mode !== 'single');
    assert.equal(fields.managed, mode === 'pool_managed');
    const payload = tenantModePayload('pool', mode, values);
    assert.equal(payload.userKind, 'pool');
    assert.equal(payload.exclusiveAutoSwitch, false);
    assert.equal(payload.accessMode, mode);
    assert.equal(payload.singleAccountId, fields.single ? 'a' : '');
    assert.deepEqual(payload.pools, fields.bindings ? values.pools : []);
    if (fields.managed) assert.equal(payload.swapPolicy, 'auto');
  }
});


test('migration checks saved bindings, active, standby and returning grants before conversion', () => {
  const tenant = { id: 't', pools: [{ poolId: 'permanent' }, { poolId: 'past', expired: true }] };
  const grants = ['active', 'standby', 'returning', 'revoked'].map(status => ({ status, id: status, tenantId: 't' }));
  grants.push({ id: 'other', status: 'active', tenantId: 'elsewhere' });
  assert.deepEqual(migrationWarnings(tenant, grants),
    ['有效绑定 permanent', '主用授权 active', '待命授权 standby', '归还中授权 returning']);
  assert.deepEqual(migrationWarnings({ ...tenant, pools: [tenant.pools[1]] }, []), []);
});

test('self lockout, empty limits and UTF-8 password boundaries', () => {
  const user = { isAdmin: true, status: 'active', maxDevices: 2 };
  assert.match(validateTenant({ ...user, status: 'suspended' }, true), /本人/);
  assert.match(validateTenant({ ...user, isAdmin: false }, true), /本人/);
  assert.match(validateTenant({ ...user, maxDevices: 0 }), /正整数/);
  for (const password of ['', '六字', '😀'.repeat(32)]) assert.equal(validateTenant({ ...user, password }), '');
  for (const password of ['hello', '😀'.repeat(33)]) assert.match(validateTenant({ ...user, password }), /UTF-8/);
});

test('hidden controls retain server preferences and limits, unchanged switches are omitted', () => {
  const existing = { maxLeases: 1, maxSharedGrants: 2, swapSilentAuto: false, swapDailyLimit: 0,
    swapAutoTriggers: [], swapPolicy: 'manual', exclusiveAutoSwitch: false };
  const payload = { accessMode: 'pool_free', swapPolicy: 'auto', swapSilentAuto: true, exclusiveAutoSwitch: false };
  preserveHiddenSettings(payload, existing);
  assert.deepEqual(payload, { accessMode: 'pool_free', maxLeases: 1, maxSharedGrants: 2,
    swapSilentAuto: false, swapDailyLimit: 0, swapAutoTriggers: [], swapPolicy: 'manual' });
});

test('new non-managed users never send stale policy fields', () => {
  const previous = { swapPolicy: 'auto', swapAutoTriggers: ['x'], swapSilentAuto: true, swapDailyLimit: 8 };
  for (const mode of ['pool_free', 'single']) {
    const body = tenantModePayload('pool', mode, previous);
    preserveHiddenSettings(body, null);
    for (const key of Object.keys(previous)) assert.ok(!Object.hasOwn(body, key));
  }
});
