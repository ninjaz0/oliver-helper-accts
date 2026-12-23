import { describeDeviceStatus, formatDeviceLabel } from './devices.js';
import { countdownText, windowFreshness } from './freshness.js';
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
const byExclusiveOrder = (a, b) => (Date.parse(a.endsAt) || Infinity) - (Date.parse(b.endsAt) || Infinity) ||
  (a.id < b.id ? -1 : a.id > b.id ? 1 : 0);

/** Chooses the card of one computer. */
export function exclusiveSelect(device, cards, now = Date.now(), busy = false, devices = []) {
  const current = cards.find((a) => a.id === device.exclusiveCurrentId);
  const choices = cards.filter((a) => a === current || a.status === 'assigned').sort(byExclusiveOrder);
  if (!choices.length) return '<span class="muted">暂无可用账号</span>';
  return `<select class="select select--sm" data-exclusive-device="${esc(device.id)}" aria-label="${esc(formatDeviceLabel(device, devices))} 使用的账号" ${busy ? 'disabled' : ''}>
    ${current ? '' : '<option value="" selected disabled>请选择账号</option>'}
    ${choices.map((a) => {
      const empty = exclusiveExhausted(a, now);
      const locked = device.exclusiveNeedsLogin?.includes(a.id);
      const state = a.status !== 'assigned' ? ' · 不可用' : locked ? (device.signsIn ? ' · 本机未登录' : ' · 需更新客户端') : empty ? ' · 已耗尽' : '';
      return `<option value="${esc(a.id)}" ${a === current ? 'selected' : state ? 'disabled' : ''}>${esc(exclusivePlan(a))}${state} · ${esc(a.email)}</option>`;
    }).join('')}</select>
    ${current ? `<div class="cell-sub">${esc(current.email)} · ${exclusivePlan(current)} · ${current.status !== 'assigned' ? '不可用' : exclusiveExhausted(current, now) ? '已耗尽' : '已选定'}</div>` : ''}
    ${choices.some((a) => device.exclusiveNeedsLogin?.includes(a.id))
      ? `<div class="cell-sub">${device.signsIn ? '未登录的账号，请在这台电脑的 Oliver ACCTS 里点「一键上号」' : '这台电脑的 Oliver ACCTS 需要更新，才能登录这些账号'}</div>` : ''}
    ${device.exclusiveAllExhausted && current && exclusiveExhausted(current, now) ? '<div class="cell-error">额度已用完，暂无可用的替代账号</div>' : ''}`;
}

export function deliveryBadge(device, devices) {
  const status = describeDeviceStatus(device);
  const confirmed = !status.revoked && device.exclusiveDeliveryState === 'confirmed';
  const at = confirmed && device.exclusiveConfirmedAt ? ' · ' + fmtDateTime(device.exclusiveConfirmedAt) : '';
  return `<span class="badge badge--${confirmed && status.hosting ? 'success' : 'neutral'}">${esc(formatDeviceLabel(device, devices))} · ${esc(status.delivery || '已选定，待同步')}${esc(at)}</span>`;
}

function portalCard(a, devices, now) {
  const users = exclusiveDevices(a, devices);
  const empty = a.status === 'assigned' && exclusiveExhausted(a, now);
  const badges = [
    a.status === 'assigned' ? '' : `<span class="badge badge--warn">${{ renewing: '正在续签登录', fault: '账号异常，等待管理员处理' }[a.status] || '等待管理员重新授权'}</span>`,
    empty ? '<span class="badge badge--warn">已耗尽</span>' : '',
    ...users.map(d => deliveryBadge(d, devices)),
  ].join('');
  return `<article class="exclusive-card${users.length ? ' is-current' : ''}">
    <div class="exclusive-window__head"><strong>${esc(a.email)}</strong><span class="badge badge--brand">${esc(exclusivePlan(a))}</span></div>
    <div class="exclusive-badges">${badges || '<span class="badge badge--neutral">没有电脑使用</span>'}</div>
    <div><div class="cell-main">剩余额度</div>${exclusiveQuota(a, now)}</div>
    <div class="cell-sub">${paused(a) ? `已暂停计时，${a.status === 'fault' ? '处理好后继续' : '在电脑上登录后继续'}` : `${esc(fmtDateTime(a.endsAt))} 到期 · <time data-exclusive-expiry datetime="${esc(a.endsAt)}">${esc(countdownText(a.endsAt, now))}</time>`}</div>
  </article>`;
}

export function exclusivePortal(cards, now = Date.now(), tenant = {}, busy = false, devices = []) {
  const ordered = cards.slice().sort(byExclusiveOrder);
  const plans = new Set(cards.filter((a) => a.status === 'assigned').map((a) => a.planType));
  const limit = plans.size === 1 && plans.has('pro') ? '周额度' : plans.size === 1 && plans.has('plus') ? '5 小时或周额度' : '额度';
  const preferences = cardsInService(cards, now) > 1 ? `<div class="exclusive-preferences field">
      <label class="checkbox-row">
        <input type="checkbox" role="switch" data-exclusive-auto-switch aria-describedby="exclusive-auto-help"
          ${tenant.exclusiveAutoSwitch ? 'checked' : ''} ${busy ? 'disabled' : ''}>
        <span>额度用完自动切换下一个账号</span>
      </label>
      <p class="field__hint" id="exclusive-auto-help">每台电脑使用的账号${limit}用完时，各自切到下一个仍有额度的账号。</p>
      <details class="field__hint quiet-details"><summary>切换规则</summary>按到期时间从早到晚循环，额度未知的账号不会被选中，恢复后不自动切回。到期时优先选有可信余额的账号，否则可能回退到余量未知或耗尽的有效账号。关闭后不自动换号，到期需手动选择。刷新仅同步已有读数。</details>
    </div>` : '';
  return `<section class="panel"><div class="panel__head">
    <h2 class="panel__title">我的独享账号</h2><span class="field__hint">${cards.length} 个账号</span></div>
    ${preferences}
    ${cards.length
      ? `<div class="exclusive-cards">${ordered.map((a) => portalCard(a, devices, now)).join('')}</div>`
      : `<div class="empty"><h3 class="empty__title">暂无可用的独享账号</h3><div class="empty__desc">${tenant.hasExclusiveHistory ? '可在商店重新购买，或联系管理员核对有效期。' : '可在商店购买，或联系管理员开通。'}</div></div>`}
  </section>`;
}
