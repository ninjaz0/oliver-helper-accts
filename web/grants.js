import { formatDeviceLabel } from './devices.js';
import { esc } from './format.js';

const openGrant = g => ['active', 'standby', 'returning'].includes(g.status);
export const rented = g => g.kind === 'lease' || g.rental === true;
const accountName = g => g.accountEmail || g.accountLabel || g.accountId;
const option = (item, reason) => ({ ...item, disabled: !!reason, reason });

export function grantCounts(grants) {
  const counts = { active: 0, standby: 0, returning: 0, total: 0 };
  for (const g of grants) {
    if (!openGrant(g)) continue;
    counts[g.status]++;
    counts.total++;
  }
  return counts;
}

function accountReason(a, draft, occupied) {
  if (a.healthStatus === 'banned') return '账号已封禁';
  if (a.healthStatus === 'auth_invalid') return '账号登录已失效';
  if (draft.eligibility !== undefined) {
    const map = draft.eligibility;
    const rule = map instanceof Map ? map.get(a.id) : map?.[a.id];
    if (rule?.canGrant !== true) return rule?.reason || '派发资格待核对';
  }
  if (a.refreshOwner !== 'server') return '账号未由服务端托管';
  if (draft.kind && draft.kind !== a.dispatchMode) return '派发模式不匹配';
  if (a.dispatchMode === 'share') return ['idle', 'shared'].includes(a.mode) ? '' : '账号当前无法共享';
  if (a.dispatchMode !== 'lease') return '派发模式未知';
  if (!a.hasRefreshToken) return '租用前需重新登录';
  return a.mode !== 'idle' || occupied.has(a.id) ? '账号已有授权或不可租用' : '';
}

// Pass snapshot lists and raw form values together. Never replace a stale
// selection with the first available option while validating a submission.
export function validateGrantDraft(draft) {
  const { accountId, deviceId, accounts = [], devices = [], tenants = [], grants = [], tenantId } = draft;
  const open = grants.filter(openGrant);
  const occupied = new Set(open.map(g => g.accountId));
  const renting = new Set(open.filter(rented).map(g => g.deviceId));
  const duplicates = new Set(open.filter(g => g.accountId === accountId).map(g => g.deviceId));
  const owners = new Map(tenants.map(t => [t.id, t]));
  const accountOptions = accounts.map(a => option(a, accountReason(a, draft, occupied)));
  const account = accountOptions.find(a => a.id === accountId);
  const kind = account?.dispatchMode;
  const deviceOptions = devices.map(d => {
    const tenant = owners.get(d.tenantId);
    if (d.status !== 'active') return option(d, '设备未启用或已吊销');
    if (tenantId && d.tenantId !== tenantId) return option(d, '设备不属于当前用户');
    if (tenant?.userKind === 'exclusive') return option(d, '独享设备请使用独享账号管理');
    if (tenant?.status && tenant.status !== 'active') return option(d, '用户已停用');
    if (duplicates.has(d.id)) return option(d, '该设备已分配此账号');
    if (kind === 'lease' && renting.has(d.id)) {
      return option(d, open.some(g => g.deviceId === d.id && g.kind === 'lease') ? '请先归还现有租约' : '该设备已在租用其他账号');
    }
    return option(d, '');
  });
  const device = deviceOptions.find(d => d.id === deviceId);
  const errors = {};
  if (!account || account.disabled) errors.accountId = account?.reason || '请重新选择可用账号';
  if (!device || device.disabled) errors.deviceId = device?.reason ||
    (devices.some(d => d.status === 'active') ? '请重新选择设备' : '请先接入设备');
  const followPoolExpiry = draft.followPoolExpiry === true;
  const raw = draft.minutes;
  if (followPoolExpiry) {
    if (draft.covered === false) errors.followPoolExpiry = '无有效号池覆盖，不能跟随号池到期';
  } else if (!['number', 'string'].includes(typeof raw) || !/^\d+$/.test(raw) || Number(raw) < 1 || Number(raw) > 43200) {
    errors.minutes = '请输入 1 至 43200 之间的整数分钟';
  }
  const ok = !Object.keys(errors).length;
  const payload = ok ? { accountId, deviceId, kind, followPoolExpiry,
    ...(followPoolExpiry ? {} : { minutes: Number(raw) }) } : null;
  const busy = open.some(g => g.deviceId === deviceId && g.status !== 'standby');
  const hint = kind === 'lease' ? '仅此设备使用，停用后账号会空出来。' +
    (busy && !renting.has(deviceId) ? '当前共享授权将转为待命。' : '') :
    kind === 'share' ? '可共享。' + (busy ? '新授权将待命，需切换后才能使用。' : '') : '';
  return { ok, errors, payload, accountOptions, deviceOptions, hint };
}

export function renderGrantTerm({ name = 'term', followPoolExpiry, covered = true }) {
  const option = (value, label, on, off) => `<label class="segmented__item${on ? ' is-active' : ''}"><input type="radio" name="${esc(name)}" value="${value}" ${off ? 'disabled' : ''} ${on ? 'checked' : ''}>${label}</label>`;
  return `<fieldset class="fieldset-plain grant-term"><legend class="field__label">有效期</legend>
    <div class="segmented">${option('follow', '跟随号池到期', followPoolExpiry, !covered)}${option('custom', '自定义时长', !followPoolExpiry)}</div>
    ${covered ? '' : '<p>无有效号池覆盖，请选择自定义时长。</p>'}
  </fieldset>`;
}

// Plain text only. Render with textContent or escape at the HTML boundary.
// Rebuild from the current snapshot at submit and re-confirm on any change.
export function buildActionConfirm(kind, target, context = {}) {
  const { devices = [], grants = [] } = context;
  const force = kind === 'forceRelease' || context.force === true;
  const revoke = kind === 'revokeDevice' || kind === 'revoke';
  const dev = revoke ? target : context.device || devices.find(d => d.id === target.deviceId) ||
    { id: target.deviceId, name: target.deviceName, online: target.deviceOnline };
  const device = formatDeviceLabel(dev, devices, { dangerous: true });
  const tenant = target.tenantName || dev.tenantName || target.tenantId || dev.tenantId;
  const local = dev.hosting ? '已连接，仍需在本机核对登录清理结果。' :
    dev.online ? '近期有联系但未托管，需恢复连接后核对本机清理。' : '设备离线，待上线后核对并清理本机登录。';
  const leaseLost = '账号将转为失联，需管理员重新登录。';
  const summary = [tenant, device, !revoke && accountName(target),
    target.pending ? '待核对' : ({ active: '生效中', standby: '待命', returning: '归还中', revoked: '已吊销' })[target.status] || target.status,
  ].filter(Boolean).join(' · ');
  let title, cloud, warning = '', cleanup = local;
  if (revoke) {
    title = '吊销设备';
    const affected = grants.filter(g => g.deviceId === dev.id && openGrant(g));
    const leases = affected.filter(g => g.kind === 'lease');
    cloud = `云端立即吊销且不可恢复，结束 ${affected.length} 项已知授权。`;
    if (leases.length) warning = `设备持有旧版租约（${leases.map(accountName).join('、')}），${leaseLost}建议先完成归还。`;
  } else if (kind === 'rotate') {
    title = '更换账号';
    cloud = target.status === 'standby' ? '仅替换待命授权，不切换当前登录。' : '切换到其他可用账号，客户端登录将随之变更。';
    cleanup = '';
  } else if (target.kind === 'lease') {
    title = force ? '强制收回租约' : target.status === 'returning' ? '再次通知归还' : '归还租约';
    cloud = force ? '云端立即强制收回租约。' : '云端立即登记归还请求，须等待设备完成归还。';
    if (force) warning = leaseLost;
  } else if (target.status === 'standby') {
    title = '收回待命授权';
    cloud = '仅移除备用授权，不影响当前登录。';
    cleanup = '';
  } else if (target.rental) {
    title = '收回租用';
    cloud = '云端立即收回，账号随即空出来。';
  } else {
    title = '收回共享授权';
    cloud = '云端立即收回授权并停止后续推送。';
  }
  return { id: target.id, title, summary, cloud, local: cleanup, warning,
    expectedStatus: revoke ? undefined : target.status,
    message: [summary, cloud, cleanup, warning].filter(Boolean).join('\n') };
}

export function interpretDeliveryOutcome(resp, action = 'grant') {
  const state = resp.deliveryState;
  if (resp.status === 'standby' || state === 'standby') {
    return { state: 'standby', message: '已添加待命授权，切换后才能使用。', needsReview: false };
  }
  const queued = resp.delivered ?? resp.pushed;
  const outcome = state || (queued === true ? 'queued' : queued === false ? 'not_queued' : 'unknown');
  const result = resp.status === 'returning' ? '已登记归还请求，等待设备完成归还。' :
    resp.status === 'lease_lost' ? '已强制收回，账号失联，需管理员重新登录。' :
    resp.status === 'revoked' || action === 'release' ? '授权已收回。' :
    action === 'revokeDevice' ? '云端已吊销，请在本机核对清理情况。' : '授权已保存。';
  const delivery = {
    queued: '通知已排队，待客户端确认。', not_queued: '通知未入队，请刷新核对设备状态。',
    offline: '设备离线，通知未送达，请上线后核对。',
    queue_full: '消息队列已满，通知未入队，请刷新核对设备状态。',
    prep_failed: '操作已落库，下发准备失败，请刷新核对授权与设备状态，勿重复提交。',
  }[outcome] || '投递状态未知，请刷新核对。';
  return { state: outcome, message: result + delivery, needsReview: outcome !== 'queued' };
}
