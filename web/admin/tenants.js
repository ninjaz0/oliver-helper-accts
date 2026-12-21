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
    swapPolicy: values.swapPolicy,
    swapAutoTriggers: values.swapAutoTriggers,
    swapSilentAuto: values.swapSilentAuto,
    swapDailyLimit: values.swapDailyLimit,
  };
}

export function userModeLabel(tenant, count = 0) {
  const label = accessModeLabel(tenant.accessMode, tenant.userKind);
  if (tenant.userKind !== 'exclusive') return label;
  return `${label} · ${count} 个账号 · 自动换号 ${tenant.exclusiveAutoSwitch ? '开' : '关'}`;
}
