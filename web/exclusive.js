import { formatDeviceLabel } from './devices.js';
import { windowFreshness } from './freshness.js';
import { esc, fmtDateTime, fmtRatio } from './format.js';

export function exclusivePlan(card) {
  return ({ plus: 'Plus', pro: 'Pro' })[card.planType] || '待识别';
}

function staleSample(card, clock) {
  return !!card.quotaError || windowFreshness(card.quotaValidUntil, clock).state !== 'current';
}

export function exclusiveExhausted(card, now = Date.now()) {
  return card.status === 'assigned' && !staleSample(card, now) && card.autoCandidate === false;
}

export function exclusiveQuota(card, now = Date.now()) {
  const windows = card.quota || [];
  const required = card.planType === 'plus' ? [18000, 604800] : [604800];
  const rows = (windows.length ? required : []).map((seconds) => {
    const name = seconds === 18000 ? '5 小时' : '周额度';
    const w = windows.find((entry) => entry.seconds === seconds);
    if (!w || staleSample(card, now)) {
      return `<div class="cell-sub">${name} · 待更新（读数待核验）</div>`;
    }
    const { remaining, resetAt } = w;
    const label = remaining > 0 && remaining < 1 ? '不足 1%' : esc(fmtRatio(remaining, 100));
    const reset = resetAt ? `${fmtDateTime(resetAt)} 重置` : '重置时间待更新';
    return `<div class="exclusive-window">
      <div class="exclusive-window__head"><span>${name}</span>
        <strong class="num">${label}${remaining === 0 ? ' · 已耗尽' : ''}</strong></div>
      <progress class="meter ${remaining <= 10 ? 'meter--warn' : 'meter--brand'}" aria-label="${name}剩余" max="100" value="${remaining}"></progress>
      <div class="cell-sub">${esc(reset)}</div></div>`;
  }).join('');
  const note = card.quotaError || (!rows && card.status === 'renewing' ? '正在续签登录' : '');
  const at = card.quotaUpdatedAt && rows ? `<div class="cell-sub">${note ? '上次读数' : '更新于'} ${esc(fmtDateTime(card.quotaUpdatedAt))}</div>` : '';
  return `<div class="exclusive-quota">${rows}${at}${note ? `<div class="cell-error">${esc(note)}</div>` : ''}${!rows && !note ? '—' : ''}</div>`;
}

/** Its service stands still until the account works again. */
const paused = (card) => !card.endsAt;

// A card is in service until its term ends, also while something is wrong with
// it. now is a time or the clock of the page.
const inService = (a, now) => a.status !== 'expired' && (paused(a) || windowFreshness(a.endsAt, now).state === 'current');

export function exclusiveForUser(snap, tenantId, now = Date.now()) {
  if (!tenantId) return [];
  return (snap.exclusiveAccounts || []).filter((a) => a.tenantId === tenantId && inService(a, now));
}

/** What depends on this number does not come and go with a passing fault. The
 * desktop client's exclusive.js counts the same way. */
export const cardsInService = (cards, now) => cards.filter((a) => inService(a, now)).length;

/** The snapshot with a choice that is being saved, or saved but not read back yet. */
export function exclusiveWithChange(tenant, devices, change) {
  if (!change) return { tenant, devices };
  if (!change.deviceId) return { tenant: { ...tenant, exclusiveAutoSwitch: change.enabled }, devices };
  return { tenant, devices: devices.map((d) => d.id === change.deviceId
    ? { ...d, exclusiveCurrentId: change.cardId, exclusiveDeliveryState: 'selected', exclusiveConfirmedAt: '', exclusiveAllExhausted: false } : d) };
}

/** The active computers that use this card. */
export function exclusiveDevices(card, devices) {
  return (devices || []).filter((d) => d.status === 'active' && d.exclusiveCurrentId === card.id);
}

// The order automatic switching tries.
export const inUseOrder = (a, b) => (Date.parse(a.endsAt) || Infinity) - (Date.parse(b.endsAt) || Infinity) ||
  (a.id < b.id ? -1 : a.id > b.id ? 1 : 0);

/** Chooses the card of one computer. */
export function exclusiveSelect(device, cards, now = Date.now(), busy = false, devices = []) {
  const current = cards.find((a) => a.id === device.exclusiveCurrentId);
  const choices = cards.filter((a) => a === current || a.status === 'assigned').sort(inUseOrder);
  if (!choices.length) return '<span class="muted">暂无可用账号</span>';
  return `<select class="select select--sm" data-exclusive-device="${esc(device.id)}" aria-label="${esc(formatDeviceLabel(device, devices))} 使用的账号" ${busy ? 'disabled' : ''}>
    ${current ? '' : '<option value="" selected disabled>请选择账号</option>'}
    ${choices.map((a) => {
      const empty = exclusiveExhausted(a, now);
      const locked = device.exclusiveNeedsLogin?.includes(a.id);
      const state = a.status !== 'assigned' ? ' · 不可用' : locked ? (device.signsIn ? ' · 本机未登录' : ' · 需更新客户端') : empty ? ' · 已耗尽' : '';
      return `<option value="${esc(a.id)}" ${a === current ? 'selected' : state ? 'disabled' : ''}>${esc(a.email)} · ${esc(exclusivePlan(a))}${state}</option>`;
    }).join('')}</select>
    ${choices.some((a) => device.exclusiveNeedsLogin?.includes(a.id))
      ? `<div class="cell-sub">${device.signsIn ? '未登录的账号，请在这台电脑的 Oliver ACCTS 里点「一键上号」' : '这台电脑的 Oliver ACCTS 需要更新，才能登录这些账号'}</div>` : ''}
    ${device.exclusiveAllExhausted && current && exclusiveExhausted(current, now) ? '<div class="cell-error">额度已用完，暂无可用的替代账号</div>' : ''}`;
}
