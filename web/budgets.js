// Personal caps span multiple devices and upstream accounts. The server
// supplies the balance and validity, including any current-period adjustment.
import { windowFreshness } from './freshness.js';
import { esc, fmtMicroUSD, fmtRatio, fmtExactInt, toEpochMs, USAGE_TZ } from './format.js';

export const plans = {
  plus:   { label: 'Plus', multiple: 1 },
  pro100: { label: 'Pro 100', multiple: 10 },
  pro200: { label: 'Pro 200', multiple: 20 },
  pro500: { label: 'Pro 500', multiple: 50 },
};
export const periods = { once: '一次性总包', day: '每天', week: '每周', month: '每月' };

const date = new Intl.DateTimeFormat('zh-CN', {
  timeZone: USAGE_TZ, year: 'numeric', month: '2-digit', day: '2-digit',
  hour: '2-digit', minute: '2-digit', hourCycle: 'h23',
});

export function budgetTime(value) {
  const ms = toEpochMs(value);
  return ms === null ? '—' : date.format(ms);
}

export const apiEquivalent = fmtMicroUSD;

const precise = new Intl.DateTimeFormat('zh-CN', { ...date.resolvedOptions(), second: '2-digit' });
function checkTime(value) {
  const ms = toEpochMs(value);
  return ms === null ? '—' : precise.format(ms);
}

const reasons = {
  ledger_mismatch: '账本不一致，请联系管理员复核',
  missing_baseline: '缺少套餐基准，请联系管理员核准',
  missing_price: '缺少模型价格，请联系管理员核准',
  missing_weight: '缺少模型权重，请联系管理员核准',
  incomplete_window: '用量记录暂不完整，请稍后重试',
  erased: '用量记录已清除，请联系管理员复核',
  overflow: '核算数值超出范围，请联系管理员复核',
  unknown: '核算原因未知，请联系管理员复核',
  incomplete_usage: '用量记录不完整，请稍后重试',
  period_ended: '已过重置时间，等待新周期核对',
  not_checked: '尚未完成首次核对',
  stale_usage: '核对结果已过期，请稍后刷新',
};

// Once-only packages have no reset. Only the ledger can establish a new balance.
export function currentBudget(b, clock) {
  if (!clock || b.state === 'off') return b;
  const ended = windowFreshness(b.resetAt, clock).stale;
  const stale = ['ok', 'waiting'].includes(b.status) && b.checkedAt &&
    windowFreshness(b.checkedAt + 60, clock).stale;
  if (ended) return { ...b, status: 'stale', warning: 0, next: null, extra: 0, unknownReason: 'period_ended' };
  if (!stale) return b;
  return { ...b, status: 'stale', warning: 0, unknownReason: b.unknownReason || 'stale_usage' };
}

export function ruleLabel(rule, upcoming = false) {
  if (rule.mode !== 'plan') return `${periods[rule.period]} · ${fmtExactInt(rule.tokens)} Token`;
  const plan = plans[rule.plan];
  if (!plan) return '套餐待核对';
  const label = `每周 · ${plan.label} × ${rule.basisPoints / 100}%`;
  if (upcoming) return label + '（按下期基准）';
  if (rule.source === 'codexradar') return label + ' · CodexRadar';
  if (rule.source !== 'local') return label;
  const shares = rule.basisPoints * plan.multiple / 10000;
  return `${label}（${shares} 份 Plus）`;
}

function badge(text, tone) {
  return `<span class="badge badge--${tone}">${esc(text)}</span>`;
}

function budgetStatus(b) {
  if (b.unknownReason === 'period_ended') return badge('新周期待核对', 'warn');
  if (b.state === 'off') return badge('规则停用', 'neutral');
  const observe = b.state === 'observe';
  let status = observe ? badge('仅观察', 'neutral') : badge('执行中', 'brand');
  switch (b.status) {
    case 'exhausted':
      return status + badge(observe ? '已达观察上限' : b.limit === 0 ? '已暂停' : '个人额度用尽', 'danger');
    case 'stale': return status + badge('用量核对延迟', 'warn');
    case 'pending': return status + badge(b.mode === 'plan' && !b.calibrationVersion ? '套餐周基准待核对' : '用量待核对', 'warn');
    case 'frozen': return status + badge('等待复核', 'danger');
    case 'waiting': status += badge('等待可用账号', 'warn'); break;
  }
  if (b.warning >= 80) status += badge(`已达 ${b.warning}%`, b.warning >= 95 ? 'danger' : 'warn');
  return status;
}

function remaining(b) {
  if (b.state === 'off') return '<span class="muted">此规则当前不限制使用</span>';
  if (b.status === 'pending' || b.status === 'frozen' || b.status === 'stale') {
    return '<span class="muted">暂时无法确认剩余额度</span>';
  }
  const radar = b.source === 'codexradar';
  const unit = radar ? 'API 等值' : b.mode === 'plan' ? '加权单位' : 'Token';
  const count = radar ? apiEquivalent : fmtExactInt;
  const ratio = b.limit > 0 ? Math.min(b.used / b.limit, 1) : 1;
  const pct = ratio < 1 ? Math.min(99.9, Math.floor(ratio * 1000) / 10) : 100;
  const tone = ratio >= 0.95 ? 'danger' : ratio >= 0.8 ? 'warn' : 'brand';
  const over = b.used > b.limit ? ` · 超出 ${count(b.used - b.limit)}` : '';
  return `<div class="budget-line">
      <span class="budget-balance">剩余 ${count(b.remaining)} ${unit}</span>
      ${b.limit > 0 ? `<span class="field__hint">已用 ${esc(fmtRatio(b.used, b.limit))}</span>` : ''}
    </div>
    ${b.limit > 0 ? `<progress class="meter meter--${tone}" max="100" value="${pct}" aria-label="个人已用比例"></progress>` : ''}
    <div class="field__hint">已用 ${count(b.used)} / ${count(b.limit)}${over}${b.extra ? ` · 含补额 ${count(b.extra)}` : ''}</div>`;
}

function deviceNotes(b) {
  const notes = [
    b.pendingCleanup > 0 ? `${fmtExactInt(b.pendingCleanup)} 台待确认清理` : '',
    b.cleanupConflicts > 0 ? `${fmtExactInt(b.cleanupConflicts)} 台清理冲突，请检查本机登录` : '',
    b.incompatibleDevices > 0 ? `${fmtExactInt(b.incompatibleDevices)} 台在线设备需更新客户端` : '',
  ].filter(Boolean);
  return notes.length ? `<p class="budget-issues">${notes.join(' · ')}</p>` : '';
}

export function renderBudget(b, { name, tenant, edit = false, preview = false, clock } = {}) {
  b = currentBudget(b, clock);
  const ended = b.unknownReason === 'period_ended';
  const label = b.scope === 'pool' ? '号池' : '单号';
  const reset = b.resetAt ? `${budgetTime(b.resetAt)} 重置` : b.period === 'once' ? '不自动重置' : '重置时间待核对';
  const info = b.state !== 'enforce' ? '' :
    b.status === 'waiting' ? '余额保留，仍在托管时可在原池恢复后继续。' :
    b.status === 'exhausted' && b.scope === 'pool' ? '该池已停止发放。额度恢复后，请在客户端重新启用托管。' :
    b.status === 'exhausted' ? '仅暂停你对该账号的使用。' :
    b.status === 'frozen' ? '请联系管理员复核额度。' : '';
  const start = b.startMs || b.periodStartMs;
  const unit = b.source === 'codexradar' ? 'API 等值估算（美元）' : b.mode === 'plan' ? '加权单位' : 'Token';
  const reason = b.unknownReason || b.reviewReason;
  const next = b.nextCheckAt && clock && windowFreshness(b.nextCheckAt, clock).stale
    ? '等待更新，请刷新' : checkTime(b.nextCheckAt);
  return `<article class="budget-row num" data-key="${esc(b.id)}">
    <div>
      <h3 class="budget-name">${tenant ? `${esc(tenant)} · ` : ''}${label} · ${esc(name || b.name || label)}</h3>
      ${ended ? '' : `<div class="cell-sub">${esc(ruleLabel(b))}${b.source === 'codexradar' ? ' · API 等价估算' : b.source === 'local' ? ' · 平台估算' : ''}</div>`}
      ${!ended && b.next ? `<div class="cell-sub">下期生效 · ${esc(ruleLabel(b.next, true))}</div>` : ''}
      <div class="cell-badges">${budgetStatus(b)}</div>
      ${edit && !b.deleted && b.mode === 'plan' && b.state === 'enforce' && b.status === 'pending' ? `<button type="button" class="btn btn--sm" data-review-remaining="${esc(b.id)}">核准本周剩余 Token</button>` : ''}
    </div>
    <div class="budget-amount">${remaining(b)}</div>
    <div class="budget-times">
      <div>核算单位 · ${unit}</div>
      <div>${start ? budgetTime(start) + ' 起算 · ' : ''}${reset}</div>
      ${!ended && b.extra > 0 ? `<div>本期补额${b.period === 'once' ? '不自动到期' : '截止 ' + budgetTime(b.extraExpiresAt || b.resetAt)}</div>` : ''}
      <div class="cell-sub">${b.checkedAt ? `${checkTime(b.checkedAt)} 核对` : '尚未核对'}</div>
      ${b.sourceAt ? `<div class="cell-sub">周估算采于 ${budgetTime(b.sourceAt)}</div>` : ''}
      ${edit && b.calibrationVersion ? `<div class="cell-sub">基准 ${esc(b.calibrationVersion)}</div>` : ''}
    </div>
    ${edit && b.deleted ? '<span class="cell-sub">账号已删除 · 只读</span>' : ''}
    ${edit && !b.deleted ? `<button type="button" class="btn btn--sm" data-budget-edit="${esc(b.id)}">调整</button>` : ''}
    ${b.status === 'waiting' && (b.waitMessage || b.nextCheckAt) ? `<p class="budget-help">${esc(b.waitMessage)}${b.nextCheckAt ? ` · 下次复核（换号） ${next}` : ''}</p>` : ''}
    ${reason ? `<p class="budget-help">${esc(reasons[reason] || '核算状态待确认，请联系管理员')}</p>` : ''}
    ${b.nextCheckAt && b.status !== 'waiting' ? `<p class="budget-help">预计复核（用量） ${next}</p>` : ''}
    ${info && !edit && !preview ? `<p class="budget-help">${info}</p>` : ''}
    ${edit || preview ? deviceNotes(b) : ''}
  </article>`;
}

// Tenant responses remove target IDs. An admin preview retains those IDs,
// so only look up accounts and pools already visible to the selected tenant.
function personalBudgets(res, context) {
  return (res.budgets || []).filter(b => b.tenantId === context.tenant.id && b.state !== 'off').map(b => currentBudget(b, context.clock));
}

export function managedStopReason(res, context) {
  const rule = personalBudgets(res, context).find(b => b.managed && b.state === 'enforce');
  switch (rule?.status) {
    case 'exhausted': return rule.limit === 0 ? '个人额度已暂停' : '个人额度已用尽';
    case 'waiting': return '等待可用账号';
    case 'frozen': return '等待复核';
    case 'pending':
    case 'stale': return '用量待核对';
    default: return '';
  }
}

function portalLabel(b, context) {
  if (b.scope === 'pool') {
    const visible = context.pools.find(p => b.targetId ? p.poolId === b.targetId : p.poolName === b.name);
    return visible?.poolName || '个人号池';
  }
  return context.accounts.find(a => a.id === (b.visibleAccountId || b.targetId))?.email || `个人账号额度（当前不可见 · ${b.id.slice(-6)}）`;
}

export function createWarningHistory() {
  let key, seen = new Map();
  function clear() {
    try { if (key) window.sessionStorage.removeItem(key); } catch { /* storage disabled */ }
    seen.clear();
    key = undefined;
  }
  return {
    clear,
    warnings(instance, res, context) {
      const next = instance && 'accts-budget-warnings:' + instance;
      if (key !== next) {
        clear();
        key = next;
        try {
          if (key) seen = new Map(JSON.parse(window.sessionStorage.getItem(key)));
        } catch { /* retain the in-memory fallback */ }
      }
      const messages = budgetWarnings(res, context, seen);
      try {
        if (key && messages.length) window.sessionStorage.setItem(key, JSON.stringify([...seen]));
      } catch { /* storage disabled */ }
      return messages;
    },
  };
}

// Deduplicate threshold banners for the lifetime of the current portal
// session, including refreshes and switches to another upstream account.
export function budgetWarnings(res, context, seen) {
  const notices = [];
  for (const b of personalBudgets(res, context)) {
    if (b.state !== 'enforce' || ![80, 95, 100].includes(b.warning)) continue;
    const period = JSON.stringify([b.tenantId, b.id, b.resetAt || 0]);
    const key = b.warning === 100 ? `${period}/${b.exhaustionSeq || 0}` : period;
    if (seen.get(key) >= b.warning) continue;
    seen.set(key, b.warning);
    seen.set(period, b.warning);
    const status = b.warning === 100 ? (b.limit === 0 ? '已暂停' : '已用尽') : `已使用 ${b.warning}% 以上`;
    notices.push(`${portalLabel(b, context)}的个人额度${status}`);
  }
  return notices;
}

export function renderPortalBudgets(res, context) {
  const own = personalBudgets(res, context);
  if (!own.length) return '';
  const rows = own.map(b => renderBudget(b, { name: portalLabel(b, context), clock: context.clock }));
  return `<div class="panel__head">
    <div><h2 class="panel__title">我的个人额度</h2>
    <div class="panel__sub">所有设备合计。池额度与单号额度同时适用时，须分别满足各项执行规则。池内换号保留池余额。时间均为北京时间。</div></div>
  </div>
  ${res.enabled === false ? '<p class="budget-notice">用量采集已暂停，下方为最近一次核对结果。</p>' : ''}
  ${rows.join('')}`;
}
