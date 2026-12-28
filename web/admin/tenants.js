import { accessModeLabel } from '../format.js';

export function initialUserKind(tenant) {
  return !tenant || tenant.userKind === 'exclusive' ? 'exclusive' : 'pool';
}

export function tenantFields(userKind, mode) {
  const pool = userKind === 'pool';
  return {
    exclusive: !pool,
    pool,
    single: pool && mode === 'single',
    bindings: pool && mode !== 'single',
    managed: pool && mode === 'pool_managed',
  };
}

export function tenantModePayload(userKind, mode, values) {
  const fields = tenantFields(userKind, mode);
  if (fields.exclusive) {
    return {
      userKind, exclusiveAutoSwitch: values.exclusiveAutoSwitch,
      accessMode: 'pool_free', singleAccountId: '', pools: [],
    };
  }
  return {
    userKind, exclusiveAutoSwitch: false, accessMode: mode,
    singleAccountId: fields.single ? values.singleAccountId : '',
    pools: fields.bindings ? values.pools : [],
    ...(fields.managed && {
      swapPolicy: values.swapPolicy,
      swapAutoTriggers: values.swapAutoTriggers,
      swapSilentAuto: values.swapSilentAuto,
      swapDailyLimit: values.swapDailyLimit,
    }),
  };
}

export function userModeLabel(tenant, count = 0) {
  const label = accessModeLabel(tenant.accessMode, tenant.userKind);
  if (tenant.userKind !== 'exclusive') return label;
  return `${label} · ${count} 个账号 · 自动换号 ${tenant.exclusiveAutoSwitch ? '开' : '关'}`;
}


// Check the saved bindings, even if the draft has unchecked all of them.
export function migrationWarnings(tenant, grants, now = Date.now()) {
  if (!tenant || tenant.userKind === 'exclusive') return [];
  const reasons = [];
  for (const pool of tenant.pools || []) {
    if (pool.expired || Date.parse(pool.expiresAt) <= now) continue;
    reasons.push('有效绑定 ' + (pool.poolName || pool.poolId));
  }
  for (const grant of grants) {
    if (grant.tenantId !== tenant.id) continue;
    const label = { active: '主用', standby: '待命', returning: '归还中' }[grant.status];
    if (label) reasons.push(`${label}授权 ${[grant.accountEmail || grant.accountLabel, grant.deviceName].filter(Boolean).join('，') || grant.id}`);
  }
  return reasons;
}

export function validateTenant(payload, self) {
  if (self && (payload.isAdmin === false || payload.status !== 'active')) return '不能停用本人或取消自己的管理员权限';
  if (!Number.isSafeInteger(payload.maxDevices) || payload.maxDevices < 1) return '设备上限必须是正整数';
  if (payload.password) {
    const length = new TextEncoder().encode(payload.password).length;
    if (length < 6 || length > 128) return '密码须为 6 至 128 个 UTF-8 字节';
  }
  return '';
}

export function preserveHiddenSettings(payload, existing) {
  if (!existing) return;
  for (const key of ['maxSharedGrants', 'maxLeases']) {
    if (Object.hasOwn(existing, key)) payload[key] = existing[key];
  }
  if (payload.accessMode !== 'pool_managed') {
    for (const key of ['swapPolicy', 'swapAutoTriggers', 'swapSilentAuto', 'swapDailyLimit']) {
      if (Object.hasOwn(existing, key)) payload[key] = existing[key];
    }
  }
  if (payload.userKind !== 'exclusive' || payload.exclusiveAutoSwitch === existing.exclusiveAutoSwitch) {
    delete payload.exclusiveAutoSwitch;
  }
}
