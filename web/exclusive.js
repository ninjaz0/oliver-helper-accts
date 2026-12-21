import { esc, fmtDateTime, fmtRemaining } from './format.js';

export function exclusivePlan(card) {
  return ({ plus: 'Plus', pro: 'Pro' })[card.planType] || '待识别';
}

export function exclusiveQuota(card, now = Date.now()) {
  const windows = card.quota || [];
  const required = card.planType === 'plus' ? [18000, 604800] : [604800];
  const rows = (windows.length ? required : []).map((seconds) => {
    const name = seconds === 18000 ? '5 小时' : '周额度';
    const w = windows.find((entry) => entry.seconds === seconds);
    if (!w || (w.resetAt && Date.parse(w.resetAt) <= now)) return `<div class="cell-sub">${name} · 待更新</div>`;
    const { remaining, resetAt } = w;
    const label = remaining > 0 && remaining < 1 ? '不足 1%' : `${Number(remaining.toFixed(1))}%`;
    const reset = resetAt ? `${fmtDateTime(resetAt)} 重置` : '重置时间待更新';
    return `<div class="exclusive-window">
      <div class="exclusive-window__head"><span>${name}</span>
        <strong class="num">${label}${remaining === 0 ? ' · 已耗尽' : ''}</strong></div>
      <progress class="meter ${remaining <= 10 ? 'meter--warn' : 'meter--brand'}" aria-label="${name}剩余" max="100" value="${remaining}"></progress>
      <div class="cell-sub">${esc(reset)}</div></div>`;
  }).join('');
  const note = card.quotaError || (!rows && card.status === 'quota_pending' ? '正在等待读数' : '');
  const at = card.quotaUpdatedAt && rows ? `<div class="cell-sub">${note ? '上次读数' : '更新于'} ${esc(fmtDateTime(card.quotaUpdatedAt))}</div>` : '';
  return `<div class="exclusive-quota">${rows}${at}${note ? `<div class="cell-error">${esc(note)}</div>` : ''}${!rows && !note ? '—' : ''}</div>`;
}

export function exclusiveForUser(snap, tenantId, now = Date.now()) {
  if (!tenantId) return [];
  return (snap.exclusiveAccounts || []).filter((a) =>
    a.tenantId === tenantId && a.status !== 'expired' && Date.parse(a.endsAt) > now);
}

export function isCurrentCard(card, tenant) {
  return card.status === 'assigned' && (tenant?.exclusiveCurrentId
    ? card.id === tenant.exclusiveCurrentId : card.isCurrent === true);
}

function portalCard(a, tenant, now, busy) {
  const current = isCurrentCard(a, tenant);
  return `<article class="exclusive-card${current ? ' is-current' : ''}">
    <div class="exclusive-window__head"><strong>${esc(a.email)}</strong><span class="badge badge--brand">${esc(exclusivePlan(a))}</span></div>
    ${current ? '<div><span class="badge badge--success">当前使用</span></div>'
      : a.status === 'assigned'
        ? `<button type="button" class="btn btn--sm" data-exclusive-current="${esc(a.id)}" ${busy ? 'disabled' : ''}>设为当前</button>`
        : '<div><span class="badge badge--warn">等待管理员重新授权</span></div>'}
    <div><div class="cell-main">剩余额度</div>${exclusiveQuota(a, now)}</div>
    <div class="cell-sub">${esc(fmtDateTime(a.endsAt))} 到期 · <time data-exclusive-expiry datetime="${esc(a.endsAt)}">${esc(fmtRemaining(a.endsAt, Math.floor(now / 1000) * 1000))}</time></div>
  </article>`;
}

export function exclusivePortal(cards, now = Date.now(), tenant = {}, busy = false) {
  return `<section class="panel"><div class="panel__head">
    <h2 class="panel__title">我的独享账号</h2><span class="field__hint">${cards.length} 个账号 · 本地时间</span></div>
    <div class="exclusive-preferences field">
      <label class="checkbox-row">
        <input type="checkbox" role="switch" data-exclusive-auto-switch aria-describedby="exclusive-auto-help"
          ${tenant.exclusiveAutoSwitch ? 'checked' : ''} ${busy ? 'disabled' : ''}>
        <span>额度用完自动切换下一个账号</span>
      </label>
      <p class="field__hint" id="exclusive-auto-help">当前账号 5 小时或周额度用完时，自动切到下一个仍有额度的账号；额度未知的账号不会被选中；恢复后不会自动切回。</p>
      ${cards.length && tenant.exclusiveAllExhausted ? '<p class="cell-error" role="status">所有账号额度都已用完，等待重置</p>' : ''}
    </div>
    ${cards.length
      ? `<div class="exclusive-cards">${cards.map((a) => portalCard(a, tenant, now, busy)).join('')}</div>`
      : '<div class="empty"><h3 class="empty__title">暂无可用的独享账号</h3><div class="empty__desc">请联系管理员开通账号。</div></div>'}
  </section>`;
}
