import assert from 'node:assert/strict';
import { test } from 'node:test';
import { initialUserKind, tenantFields, tenantModePayload, userModeLabel } from '../admin/tenants.js';
import { accessModeLabel, accountModeMeta, dispatchModeMeta, grantKindMeta } from '../format.js';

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
  assert.equal(grantKindMeta('lease').label, '单设备租用');
  assert.equal(grantKindMeta('share').label, 'A 共享');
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
