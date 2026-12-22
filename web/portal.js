import { api, createStatePoller, setUnauthorizedHandler, watchSessionChanges } from './api.js';
import { exclusiveForUser, exclusivePortal, exclusiveSelect, exclusiveWithChange } from './exclusive.js';
import { budgetWarnings, managedStopReason, renderPortalBudgets } from './budgets.js';
import {
  esc,
  fmtDateTime,
  deviceStatusText,
  fmtRemaining,
  fmtPoolExpiry,
  portalAccountModeMeta,
  grantStatusMeta,
  renderQuotaMini,
  createToaster,
  setBusy,
  portalHealthMeta,
  swapStatusMeta,
  fmtBytes,
  fmtDate,
  copyText,
  USAGE_TZ,
  usageRange,
  usageTotals,
  renderUsageDeviceChip,
  fmtTokens,
  fmtExactInt,
  renderUsageTrendSVG,
  fmtPlan,
} from './format.js';

const $ = (sel, root = document) => root.querySelector(sel);
const toast = createToaster($('#toast-region'));

const state = {
  snap: null,
  selectedTenantId: '',
  exclusivePending: new Set(),
  // The choice being saved, per tenant; an older snapshot must not flip it
  // back. `after` is the snapshot it outlives once saved.
  exclusiveExpected: new Map(),
  context: null,
  quotaRefreshing: false,
  quotaController: null,
  // Usage section: loaded on demand per tenant scope, never via /api/state polling.
  usage: { days: 30, by: 'device', key: null, window: null, controller: null, breakdownController: null },
};

const modal = $('#portal-modal');
function openModal(title, bodyHTML, footHTML = '', { compact = false } = {}) {
  modal.classList.toggle('modal--compact', compact);
  $('#pm-title').textContent = title;
  $('#pm-body').innerHTML = bodyHTML;
  $('#pm-foot').innerHTML = footHTML;
  $('#pm-foot').hidden = !footHTML;
  if (!modal.open) modal.showModal();
}
function closeModal() {
  if (modal.open) modal.close();
  $('#pm-title').textContent = '';
  $('#pm-body').replaceChildren();
  $('#pm-foot').replaceChildren();
}
modal.addEventListener('cancel', (e) => {
  e.preventDefault();
  closeModal();
});
$('#pm-close').addEventListener('click', closeModal);
modal.addEventListener('click', (e) => {
  if (e.target === modal) closeModal();
});

function showView(v) {
  $('#portal-boot').hidden = v !== 'boot';
  $('#portal-login').hidden = v !== 'login';
  $('#portal-app').hidden = v !== 'app';
}

const poller = createStatePoller({
  canPoll: () => !document.hidden && !modal.open,
  onSnapshot(snap) {
    state.snap = snap;
    render();
  },
  onError: (err) => toast(err.message || '刷新失败', 'error'),
});
const refresh = poller.refresh;
let exclusiveDeadline;
let clockSnapshot, clockBase, clockStarted, wallStarted;

function portalTime(source) {
  if (clockSnapshot !== source) {
    clockSnapshot = source;
    clockBase = Date.parse(source.serverTime);
    clockStarted = performance.now();
    wallStarted = Date.now();
  }
  // Some platforms pause the monotonic clock while asleep. A wall-clock
  // rollback must never extend the deadline seen before suspend.
  const elapsed = Math.max(performance.now() - clockStarted, Date.now() - wallStarted);
  return Number.isFinite(clockBase) ? clockBase + elapsed : Date.now();
}

document.addEventListener('visibilitychange', () => {
  if (!document.hidden && state.snap?.exclusiveAccounts?.length) {
    render();
    refresh(true);
  }
});

// At a quota reset or account deadline rebuild the affected view. During the
// last minute only touch the countdown so focused controls stay in place.
function watchExclusiveDeadlines(source, cards, now) {
  let cutoff = Infinity;
  for (const a of cards) {
    const end = Date.parse(a.endsAt);
    if (Number.isFinite(end)) cutoff = Math.min(cutoff, end);
    for (const window of a.quota || []) {
      const reset = Date.parse(window.resetAt);
      if (reset > now) cutoff = Math.min(cutoff, reset);
    }
  }
  if (cutoff === Infinity) return;
  function tick() {
    if (state.snap !== source) return;
    const current = portalTime(source);
    const left = cutoff - current;
    if (left <= 0) { render(); refresh(true); return; }
    let delay = Math.min(left, 2147483647);
    if (left <= 60000) {
      const second = Math.floor(current / 1000) * 1000;
      for (const el of document.querySelectorAll('[data-exclusive-expiry]')) {
        el.textContent = fmtRemaining(el.dateTime, second);
      }
      delay = Math.min(delay, second + 1000 - current);
    } else {
      delay = Math.min(delay, left - 60000);
    }
    exclusiveDeadline = setTimeout(tick, Math.ceil(delay));
  }
  tick();
}

function returnToLogin() {
  clearTimeout(exclusiveDeadline);
  clockSnapshot = null;
  // A slow request from the old session must not lock the next one's controls.
  state.exclusivePending = new Set();
  state.exclusiveExpected = new Map();
  $('#toast-region').replaceChildren();
  poller.stop();
  closeModal();
  state.quotaController?.abort();
  state.quotaController = null;
  state.quotaRefreshing = false;
  resetPortalUsage();
  resetPortalBudgets();
  state.snap = null;
  state.selectedTenantId = '';
  state.context = null;
  $('#portal-content').replaceChildren();
  $('#portal-tenant-select').replaceChildren();
  $('#portal-tenant-name').textContent = '';
  $('#portal-brand-tenant').hidden = true;
  $('#portal-tenant-meta').textContent = '';
  $('#portal-tenant-meta').hidden = true;
  $('#portal-login-error').hidden = true;
  const user = $('#portal-user');
  if (user) user.value = '';
  const key = $('#portal-key');
  key.type = 'password';
  key.value = '';
  showView('login');
  (user || key).focus();
}

watchSessionChanges(returnToLogin);
setUnauthorizedHandler(() => {
  if (!$('#portal-login').hidden) return;
  const expired = Boolean(state.snap);
  returnToLogin();
  if (expired) toast('会话已过期，请重新登录', 'error');
});

async function boot() {
  showView('boot');
  $('#portal-boot-err').hidden = true;
  try {
    state.snap = await api.state();
    enterPortal();
  } catch (err) {
    if (err.status === 401) return;
    $('#portal-boot-err-msg').textContent = err.message || '无法连接服务';
    $('#portal-boot-err').hidden = false;
  }
}

$('#btn-portal-retry').addEventListener('click', boot);
$('#btn-portal-toggle-key').addEventListener('click', () => {
  const inp = $('#portal-key');
  inp.type = inp.type === 'password' ? 'text' : 'password';
});

$('#portal-login-form').addEventListener('submit', async (e) => {
  e.preventDefault();
  const errEl = $('#portal-login-error');
  const btn = $('#portal-login-submit');
  const username = ($('#portal-user')?.value || '').trim();
  const password = $('#portal-key').value;
  errEl.hidden = true;
  if (!username || !password) {
    errEl.textContent = '请输入账号和密码';
    errEl.hidden = false;
    return;
  }
  setBusy(btn, true, '登录中…');
  try {
    const res = await api.loginCredentials(username, password);
    $('#portal-key').value = '';
    if (res?.role === 'platform') {
      // Administrators land in the Admin Console; 「用户门户」 brings them back.
      window.location.href = '/admin/';
      return;
    }
    state.snap = await api.state();
    enterPortal();
  } catch (err) {
    errEl.textContent = err.message || '登录失败';
    errEl.hidden = false;
  } finally {
    setBusy(btn, false);
  }
});

$('#btn-portal-logout').addEventListener('click', async (e) => {
  const btn = e.currentTarget;
  btn.disabled = true;
  poller.stop();
  try {
    await api.logout();
    returnToLogin();
    toast('已退出登录');
  } catch {
    toast('服务端登出请求失败，会话可能仍有效，请重试', 'error');
    if (state.snap) poller.start();
  } finally {
    btn.disabled = false;
  }
});

async function triggerPortalQuotaRefresh(force = false) {
  if (!state.snap || !state.context?.accounts?.length || state.context.tenant.userKind === 'exclusive') return;
  if (state.quotaRefreshing && !force) return;
  state.quotaController?.abort();
  const controller = new AbortController();
  state.quotaController = controller;
  state.quotaRefreshing = true;
  try {
    const res = await api.checkAllUsage(force, { signal: controller.signal, timeoutMs: 30000 });
    if (controller.signal.aborted) return;
    if (res && (res.checked > 0 || force)) {
      await refresh(true);
    }
  } catch {
    // Non-blocking background refresh.
  } finally {
    if (state.quotaController === controller) {
      state.quotaController = null;
      state.quotaRefreshing = false;
      if (state.snap) render();
    }
  }
}

function enterPortal() {
  $('#toast-region').replaceChildren();
  // An administrator previewing the portal starts on their own user account.
  if (state.snap?.role === 'platform' && !state.selectedTenantId && state.snap.tenantId) {
    state.selectedTenantId = state.snap.tenantId;
  }
  showView('app');
  render();
  poller.start();
  triggerPortalQuotaRefresh(false);
}

$('#btn-portal-refresh').addEventListener('click', async () => {
  const btn = $('#btn-portal-refresh');
  setBusy(btn, true);
  await triggerPortalQuotaRefresh(true);
  if (!$('#portal-usage').hidden) loadPortalUsage();
  await refresh(false);
  setBusy(btn, false);
});

function pct(used, max) {
  if (!max || max <= 0) return used > 0 ? 100 : 0;
  return Math.min(100, Math.round((used / max) * 100));
}

const tenantSelect = $('#portal-tenant-select');
tenantSelect.addEventListener('change', () => {
  if (state.snap?.role !== 'platform') return;
  state.selectedTenantId = tenantSelect.value;
  render();
});

// Latest-ending binding first; permanent bindings ('' expiry) win.
function widestBinding(bindings) {
  let best = null;
  for (const b of bindings) {
    if (!best || !b.expiresAt || (best.expiresAt && Date.parse(b.expiresAt) > Date.parse(best.expiresAt))) best = b;
    if (!best.expiresAt) break;
  }
  return best;
}

// Builds the tenant's view for both a tenant login and a platform preview.
// Only accounts covered by an unexpired pool are usable; each carries the
// covering pool's name and real availability (never the internal AT clock).
function tenantContext(source, tenant) {
  const mode = tenant.accessMode || 'pool_free';
  const target = mode === 'single' ? tenant.singleAccountId : tenant.currentAccountId;
  const poolNames = new Map((source.pools || []).map((p) => [p.id, p.name]));
  const pools = mode === 'single'
    ? []
    : (tenant.pools || []).map((b) => ({ ...b, poolName: b.poolName || poolNames.get(b.poolId) || '号池' }));
  const activePools = pools.filter((b) => !b.expired);
  const shownPools = new Set((source.pools || []).filter((p) => p.showActiveUsers).map((p) => p.id));
  const accounts = [];
  if (mode === 'single') {
    const a = (source.accounts || []).find((x) => x.id === target);
    if (a) {
      accounts.push({ ...a, poolIds: [], poolName: '', availableUntil: '', showActiveUsers: false });
    }
  } else {
    for (const a of source.accounts || []) {
      if (mode === 'pool_managed' && a.id !== target) continue;
      const covering = activePools.filter((b) => a.poolIds?.includes(b.poolId));
      if (!covering.length && source.role === 'platform') continue;
      if (!covering.length && mode === 'pool_free') continue;
      const best = widestBinding(covering);
      accounts.push({
        ...a,
        poolIds: covering.map((b) => b.poolId),
        poolName: best?.poolName || '',
        // The server computes this for tenant sessions; derive it for platform previews.
        availableUntil: source.role === 'tenant' ? (a.availableUntil || '') : (best?.expiresAt || ''),
        showActiveUsers: source.role === 'tenant' ? Boolean(a.showActiveUsers) : covering.some((b) => shownPools.has(b.poolId)),
      });
    }
  }
  const swapRequests = (source.swapRequests || []).filter((r) => r.tenantId === tenant.id);
  return {
    tenant,
    mode,
    pools,
    activePools,
    swapRequests,
    pendingSwap: swapRequests.some((r) => r.status === 'pending'),
    agentEndpoint: source.agentEndpoint,
    accounts,
    devices: source.devices.filter((d) => d.tenantId === tenant.id),
    grants: source.grants.filter((g) => g.tenantId === tenant.id),
  };
}

// A selector for the focused control inside root, or '' when focus is elsewhere.
const FOCUS_KEYS = ['data-exclusive-auto-switch', 'data-exclusive-device', 'data-p-action', 'data-p-assign', 'data-p-rotate', 'data-p-revoke', 'data-open-download'];
function focusKey(root) {
  const el = document.activeElement;
  if (!el || !root.contains(el)) return '';
  const attr = FOCUS_KEYS.find((name) => el.hasAttribute(name));
  return attr ? `[${attr}="${CSS.escape(el.getAttribute(attr))}"]` : '';
}

function render() {
  clearTimeout(exclusiveDeadline);
  const source = state.snap;
  if (!source) return;
  const isPlatform = source.role === 'platform';
  const id = isPlatform ? state.selectedTenantId : source.tenantId;
  const tenant = source.tenants.find((t) => t.id === id) || (isPlatform ? source.tenants[0] : null);
  if (state.context && state.context.tenant.id !== tenant?.id) closeModal();
  state.selectedTenantId = tenant?.id || '';
  state.context = tenant ? tenantContext(source, tenant) : null;

  $('#btn-back-admin').hidden = !isPlatform;
  $('#portal-context').hidden = !isPlatform;
  if (isPlatform) {
    const label = (t) => `${t.name} · ${t.id}`;
    const changed = source.tenants.length !== tenantSelect.options.length || source.tenants.some((t, i) => {
      const option = tenantSelect.options[i];
      return option.value !== t.id || option.textContent !== label(t);
    });
    if (changed) tenantSelect.replaceChildren(...source.tenants.map((t) => new Option(label(t), t.id)));
    tenantSelect.value = state.selectedTenantId;
    tenantSelect.disabled = !tenant;
  } else {
    tenantSelect.replaceChildren();
  }
  $('#portal-tenant-name').textContent = tenant ? tenant.name : '';
  $('#portal-brand-tenant').hidden = !tenant;
  // The tenant account itself never expires; validity lives on each pool.
  // Exclusive cards carry their own Plus or Pro plan.
  const planLabel = tenant && tenant.userKind !== 'exclusive' ? tenant.planName : '';
  $('#portal-tenant-meta').textContent = planLabel;
  $('#portal-tenant-meta').hidden = !planLabel;
  const content = $('#portal-content');
  if (!tenant) {
    content.innerHTML = `
      <section class="panel empty">
        <h2 class="empty__title">暂无可用租户</h2>
        ${isPlatform ? '<a class="btn btn--primary" href="/admin/">前往管理后台</a>' : ''}
      </section>`;
    syncPortalUsage();
    return;
  }
  const snap = state.context;
  const grantsByDev = new Map();
  for (const g of snap.grants) {
    if (!grantsByDev.has(g.deviceId)) grantsByDev.set(g.deviceId, []);
    grantsByDev.get(g.deviceId).push(g);
  }
  const online = snap.devices.filter((d) => d.status === 'active' && d.online).length;

  const now = portalTime(source);
  const showExclusive = tenant.userKind === 'exclusive';
  const exclusive = showExclusive ? exclusiveForUser(source, tenant.id, now) : [];
  const quotaHTML = renderQuotaCards(tenant, online, showExclusive || snap.mode !== 'pool_free');
  const change = state.exclusiveExpected.get(tenant.id);
  if (change?.after && change.after !== source) state.exclusiveExpected.delete(tenant.id);
  const shown = exclusiveWithChange(tenant, snap.devices, state.exclusiveExpected.get(tenant.id));
  const accountsHTML = showExclusive ? exclusivePortal(exclusive, now, shown.tenant, state.exclusivePending.has(tenant.id), shown.devices) : snap.mode === 'pool_free' ? `
    <section class="panel">
      <div class="panel__head">
        <h2 class="panel__title">我的号池</h2>
        <span class="field__hint">${snap.activePools.length} 个有效</span>
      </div>
      ${snap.pools.length === 0
        ? `<div class="empty"><div class="empty__title">暂未开通号池</div><div class="empty__desc">请联系管理员开通账号池。</div></div>`
        : `<div class="portal-pool-grid">
            ${snap.pools.map((b) => {
              const { label, cls } = b.expired ? { label: '已过期', cls: 'badge--danger' } : fmtPoolExpiry(b.expiresAt);
              const count = b.expired ? 0 : snap.accounts.filter((a) => a.poolIds.includes(b.poolId)).length;
              return `<div class="pool-card ${b.expired ? 'is-expired' : ''}">
                <div class="pool-card__head">
                  <span class="pool-card__name">${esc(b.poolName)}</span>
                  <span class="badge ${cls}">${esc(label)}</span>
                </div>
                <div class="pool-card__meta">
                  <span>${b.expired ? '续期后恢复可用' : `${count} 个可用账号`}</span>
                  <span class="num">${b.expiresAt ? `${b.expired ? '已于' : '至'} ${esc(fmtDateTime(b.expiresAt))}` : '长期有效'}</span>
                </div>
              </div>`;
            }).join('')}
          </div>`}
    </section>

    <section class="panel">
      <div class="panel__head">
        <h2 class="panel__title">可用账号</h2>
        <button type="button" class="btn btn--primary btn--sm" data-p-action="grant" ${snap.accounts.length ? '' : 'disabled'}>分配授权</button>
      </div>
      ${snap.accounts.length === 0
        ? snap.activePools.length === 0
          ? `<div class="empty"><div class="empty__title">当前暂无有效账号池</div><div class="empty__desc">请联系管理员开通或续期，已登记设备不受影响。</div></div>`
          : `<div class="empty"><div class="empty__title">暂无可用账号</div></div>`
        : `<div class="portal-account-grid">
            ${snap.accounts.map((a) => {
              const mm = portalAccountModeMeta(a.mode);
              const hm = portalHealthMeta(a.healthStatus);
              const canAssign = a.refreshOwner === 'server' && !isBlockedHealth(a.healthStatus) && (
                a.dispatchMode === 'lease'
                  ? (a.mode === 'idle' && a.hasRefreshToken)
                  : a.dispatchMode === 'share'
                    && (a.mode === 'idle' || a.mode === 'shared')
              );
              return `<div class="acc-tile">
                <div class="acc-tile__head">
                  <div>
                    <div class="cell-main">${esc(a.email || a.label)}</div>
                    <div class="cell-sub">${esc(fmtPlan(a.planType) || 'ChatGPT')}${a.showActiveUsers && a.dispatchMode === 'share' ? ` · ${a.activeUsers} 人使用` : ''}</div>
                  </div>
                  <div class="cell-badges">
                    ${a.mode !== 'idle' ? `<span class="badge ${mm.cls}">${esc(mm.label)}</span>` : ''}
                    ${hm ? `<span class="badge ${hm.cls}">${esc(hm.label)}</span>` : ''}
                  </div>
                </div>
                ${renderQuotaMini(a.quota, state.quotaRefreshing && !a.quota)}
                <div class="acc-tile__foot">
                  <span class="acc-tile__pool" title="所属号池有效期">${esc(a.poolName)} · ${esc(fmtPoolExpiry(a.availableUntil).label)}</span>
                  <button type="button" class="btn btn--sm" data-p-assign="${esc(a.id)}" ${canAssign ? '' : 'disabled'}>分配</button>
                </div>
              </div>`;
            }).join('')}
          </div>`}
    </section>

` : renderMyAccount(snap);
  const grantsHTML = !showExclusive && snap.mode === 'pool_free' ? `
    <section class="panel">
      <div class="panel__head">
        <h2 class="panel__title">已分配授权</h2>
      </div>
      ${snap.grants.length === 0
        ? `<div class="empty"><div class="empty__title">暂无授权</div></div>`
        : `<div class="table-wrap"><table>
            <thead><tr><th>设备</th><th>账号</th><th>状态</th><th>剩余</th><th class="actions-heading">操作</th></tr></thead>
            <tbody>
              ${snap.grants.map((g) => `<tr>
                <td>
                  <div class="cell-main cell-status">
                    <span class="dot ${g.deviceOnline ? 'dot--online' : 'dot--offline'}"></span>
                    <span>${esc(g.deviceName)}</span>
                  </div>
                </td>
                <td><div class="cell-main">${esc(g.accountEmail || g.accountLabel)}</div></td>
                <td>
                  <span class="badge ${grantStatusMeta(g.status).cls}">${esc(grantStatusMeta(g.status).label)}</span>
                </td>
                <td class="num">
                  <div>${g.endsAt ? esc(fmtRemaining(g.endsAt)) : '永久'}</div>
                  ${g.followPoolExpiry ? '<div class="cell-sub">跟随号池</div>' : ''}
                </td>
                <td>
                  <div class="row-actions">
                    ${g.kind === 'share' ? `<button type="button" class="btn btn--sm" data-p-rotate="${esc(g.id)}">换号</button>` : ''}
                    <button type="button" class="btn btn--ghost-danger btn--sm" data-p-release="${esc(g.id)}">${g.kind === 'lease' ? '归还' : '收回'}</button>
                  </div>
                </td>
              </tr>`).join('')}
            </tbody>
          </table></div>`}
    </section>

` : '';
  const devicesHTML = `
    <section class="panel">
      <div class="panel__head">
        <h2 class="panel__title">设备</h2>
      </div>
      ${showExclusive ? '<div class="empty__desc exclusive-notice">每台电脑可以使用不同的账号。已上号的电脑会自动更换，离线时等联网后更换。未上号的电脑请在客户端点击「一键上号」。</div>' : ''}
      ${showExclusive && !snap.devices.length ? '' : snap.devices.length === 0
        ? `<div class="empty">
            <div class="empty__title">暂无设备</div>
            <div class="empty__desc">在客户端使用账号密码登录。</div>
            <button type="button" class="btn btn--primary btn--sm" data-open-download>
              <svg class="icon"><use href="#i-download"></use></svg><span>下载客户端</span>
            </button>
          </div>`
        : `<div class="table-wrap"><table class="device-table">
            <thead><tr><th>设备</th><th>状态</th><th>环境</th><th>${showExclusive ? '使用的账号' : '授权'}</th><th class="actions-heading">操作</th></tr></thead>
            <tbody>
              ${shown.devices.map((d) => {
                const devGrants = grantsByDev.get(d.id) || [];
                const activeG = devGrants.find((x) => x.status !== 'standby') || null;
                const standbyCount = devGrants.filter((x) => x.status === 'standby').length;
                const ai = d.appInfo || {};
                const envStr = [ai.desktopAppName && `${ai.desktopAppName} ${ai.desktopAppVersion || ''}`.trim(), ai.codexCliVersion && `CLI ${ai.codexCliVersion}`].filter(Boolean).join(' · ');
                const dotCls = d.status === 'revoked' ? 'dot--revoked' : d.online ? 'dot--online' : 'dot--offline';
                return `<tr>
                  <td><div class="cell-main">${esc(d.name)}</div><div class="cell-sub">${esc(d.os || '?')}/${esc(d.arch || '?')}</div></td>
                  <td><span class="dot ${dotCls}"></span> ${esc(deviceStatusText(d))}</td>
                  <td data-label="环境">${envStr ? esc(envStr) : '<span class="muted">—</span>'}</td>
                  ${showExclusive ? `<td data-label="使用的账号">${d.status === 'active' ? exclusiveSelect(d, exclusive, now, state.exclusivePending.has(tenant.id)) : '<span class="muted">—</span>'}</td>` : `<td data-label="授权">${activeG ? `${esc(activeG.accountEmail || activeG.accountLabel)}${standbyCount > 0 ? ` · +${standbyCount}` : ''}` : standbyCount > 0 ? `<span class="muted">待命 ${standbyCount}</span>` : '<span class="muted">—</span>'}</td>`}
                  <td>
                    <div class="row-actions">
                      ${d.status === 'active'
                        ? `<button type="button" class="btn btn--ghost-danger btn--sm" data-p-revoke="${esc(d.id)}">吊销</button>`
                        : '<span class="muted">已失效</span>'}
                    </div>
                  </td>
                </tr>`;
              }).join('')}
            </tbody>
          </table></div>`}
    </section>

`;
  const swapsHTML = !showExclusive && snap.mode === 'pool_managed' ? renderSwapHistory(snap) : '';
  // innerHTML replaces every control; keep keyboard focus on the same one.
  const focused = focusKey(content);
  content.innerHTML = quotaHTML + accountsHTML + grantsHTML + devicesHTML + swapsHTML;
  if (focused) content.querySelector(focused)?.focus();
  if (showExclusive) {
    resetPortalUsage();
    resetPortalBudgets();
    if (exclusive.length) watchExclusiveDeadlines(source, exclusive, now);
  } else {
    syncPortalUsage();
  }
}

function isBlockedHealth(status) {
  return status === 'banned' || status === 'auth_invalid';
}

function renderQuotaCards(tenant, online, compact) {
  return `
    <section class="quota-cards">
      <div class="quota-card">
        <div class="quota-card__top">
          <span class="quota-card__label">设备</span>
          <span class="quota-card__num">${tenant.activeDevices}<span class="quota-card__of"> / ${tenant.maxDevices}</span></span>
        </div>
        <progress class="meter meter--brand" max="100" value="${pct(tenant.activeDevices, tenant.maxDevices)}"></progress>
      </div>
      <div class="quota-card">
        <div class="quota-card__top">
          <span class="quota-card__label">在线</span>
          <span class="quota-card__num">${online}</span>
        </div>
        <span class="quota-card__hint"><span class="dot ${online > 0 ? 'dot--online' : 'dot--offline'}"></span>${online > 0 ? '设备在线' : '暂无在线设备'}</span>
      </div>
      ${compact ? '' : `<div class="quota-card">
        <div class="quota-card__top">
          <span class="quota-card__label">已分配授权</span>
          <span class="quota-card__num">${(tenant.activeShared || 0) + (tenant.activeLeases || 0)}</span>
        </div>
        <span class="quota-card__hint">生效授权</span>
      </div>`}
    </section>

`;
}

function renderMyAccount(snap) {
  const a = snap.accounts[0];
  const managed = snap.mode === 'pool_managed';
  const poolsHTML = managed && snap.pools.length > 0 ? `
    <section class="panel">
      <div class="panel__head">
        <h2 class="panel__title">我的号池</h2>
        <span class="field__hint">${snap.activePools.length} 个有效</span>
      </div>
      <div class="portal-pool-grid">
        ${snap.pools.map((b) => {
          const { label, cls } = b.expired ? { label: '已过期', cls: 'badge--danger' } : fmtPoolExpiry(b.expiresAt);
          return `<div class="pool-card ${b.expired ? 'is-expired' : ''}">
            <div class="pool-card__head">
              <span class="pool-card__name">${esc(b.poolName)}</span>
              <span class="badge ${cls}">${esc(label)}</span>
            </div>
            <div class="pool-card__meta">
              <span>${b.expired ? '续期后恢复可用' : '生效中'}</span>
              <span class="num">${b.expiresAt ? `${b.expired ? '已于' : '至'} ${esc(fmtDateTime(b.expiresAt))}` : '长期有效'}</span>
            </div>
          </div>`;
        }).join('')}
      </div>
    </section>` : '';
  const swapBtn = managed && a
    ? (snap.pendingSwap
      ? '<button type="button" class="btn btn--sm" disabled>换号审批中</button>'
      : '<button type="button" class="btn btn--primary btn--sm" data-p-action="swap">申请换号</button>')
    : '';
  if (!a) {
    const emptyTitle = managed && snap.activePools.length === 0 ? '当前暂无有效账号池' : '暂未分配账号';
    const emptyDesc = managed && snap.activePools.length === 0
      ? '<div class="empty__desc">请联系管理员开通或续期，已登记设备不受影响。</div>'
      : '';
    return `${poolsHTML}<section class="panel">
      <div class="panel__head"><h2 class="panel__title">我的账号</h2>${swapBtn}</div>
      <div class="empty"><div class="empty__title" ${managed && snap.activePools.length ? 'id="managed-empty"' : ''}>${emptyTitle}</div>${emptyDesc}</div>
    </section>`;
  }
  const hm = portalHealthMeta(a.healthStatus);
  const footParts = [];
  if (managed && a.poolName) footParts.push(`${a.poolName} · ${fmtPoolExpiry(a.availableUntil).label}`);
  if (a.healthStatus === 'rate_limited' && a.rateLimitResetAt) footParts.push(`限流恢复：${fmtRemaining(a.rateLimitResetAt)}`);
  return `${poolsHTML}<section class="panel">
    <div class="panel__head"><h2 class="panel__title">我的账号</h2>${swapBtn}</div>
    <div class="account-hero">
      <div class="account-hero__id">
        <span class="account-hero__avatar" aria-hidden="true">${esc(([...(a.email || a.label || '').trim()][0] || '?').toUpperCase())}</span>
        <div class="account-hero__text">
          <div class="account-hero__name">${esc(a.email || a.label)}</div>
          <div class="cell-sub">${esc(fmtPlan(a.planType) || 'ChatGPT')}${a.showActiveUsers && a.dispatchMode === 'share' ? ` · ${a.activeUsers} 人使用` : ''}</div>
          ${hm ? `<div class="cell-badges account-hero__badges"><span class="badge ${hm.cls}">${esc(hm.label)}</span></div>` : ''}
        </div>
      </div>
      <div class="account-hero__quota">
        <div class="account-hero__label">账号窗口已用</div>
        ${renderQuotaMini(a.quota, state.quotaRefreshing && !a.quota)}
      </div>
    </div>
    ${footParts.length ? `<div class="account-hero__foot">${esc(footParts.join(' · '))}</div>` : ''}
  </section>`;
}

function renderSwapHistory(snap) {
  if (!snap.swapRequests.length) return '';
  return `<section class="panel">
    <div class="panel__head"><h2 class="panel__title">换号记录</h2></div>
    <div class="table-wrap"><table>
      <thead><tr><th>时间</th><th>原账号</th><th>新账号</th><th>状态</th></tr></thead>
      <tbody>
        ${snap.swapRequests.slice(0, 20).map((r) => {
          const sm = swapStatusMeta(r.status);
          return `<tr>
            <td class="num muted">${esc(fmtDateTime(r.createdAt))}</td>
            <td>${esc(r.oldAccountLabel || '—')}</td>
            <td>${r.newAccountLabel ? esc(r.newAccountLabel) : '<span class="muted">—</span>'}</td>
            <td><span class="badge ${sm.cls}">${esc(sm.label)}</span>${r.reason ? `<div class="cell-sub">${esc(r.reason)}</div>` : ''}</td>
          </tr>`;
        }).join('')}
      </tbody>
    </table></div>
  </section>`;
}

function openSwapModal() {
  const snap = state.context;
  if (!snap || snap.mode !== 'pool_managed' || snap.pendingSwap) return;
  openModal(
    '申请换号',
    `<form id="ps-form" class="form-stack">
      <div class="field">
        <label class="field__label" for="ps-reason">原因（可选）</label>
        <input id="ps-reason" class="input" maxlength="200">
      </div>
      <div id="ps-err" class="form-error" hidden></div>
    </form>`,
    `<button type="button" class="btn" id="ps-cancel">取消</button>
     <button type="submit" form="ps-form" class="btn btn--primary" id="ps-ok">提交</button>`
  );
  $('#ps-cancel').addEventListener('click', closeModal);
  $('#ps-form').addEventListener('submit', async (e) => {
    e.preventDefault();
    const btn = $('#ps-ok');
    const errEl = $('#ps-err');
    errEl.hidden = true;
    setBusy(btn, true, '检测中…');
    try {
      const tenantId = state.snap?.role === 'platform' ? snap.tenant.id : '';
      const res = await api.requestSwap($('#ps-reason').value.trim(), tenantId);
      toast(res.message || (res.autoSwapped ? '已自动换号' : '已提交换号申请'), 'success');
      if (btn.isConnected) closeModal();
      await refresh(true);
    } catch (err) {
      errEl.textContent = err.message;
      errEl.hidden = false;
    } finally {
      setBusy(btn, false);
    }
  });
}

function openGrantModal(preselectAccountId = '') {
  const snap = state.context;
  if (!snap) return;
  const leased = new Set(snap.grants.filter((g) => g.kind === 'lease').map((g) => g.deviceId));
  const grantCount = new Map();
  for (const g of snap.grants) grantCount.set(g.deviceId, (grantCount.get(g.deviceId) || 0) + 1);
  let minutes = 1440;
  // Tenant grants follow the pool's expiry by default.
  let follow = true;

  function draw(accountId = preselectAccountId, deviceId = '') {
    // One flat list: the dispatch mode is a property of each account, not a user choice.
    const eligible = snap.accounts.filter((a) => {
      if (a.refreshOwner !== 'server' || isBlockedHealth(a.healthStatus)) return false;
      if (a.dispatchMode === 'share') return a.mode === 'idle' || a.mode === 'shared';
      if (a.dispatchMode === 'lease') return a.mode === 'idle' && a.hasRefreshToken;
      return false;
    });
    const selected = eligible.find((a) => a.id === accountId) || (accountId ? null : eligible[0]) || null;
    const selectedKind = selected?.dispatchMode || '';
    // A device may hold at most one exclusive account at a time.
    const eligibleDevices = snap.devices.filter((d) => d.status === 'active' && (selectedKind !== 'lease' || !leased.has(d.id)));
    const until = selected?.availableUntil || '';
    openModal(
      '分配授权',
      `
        <form id="pg-form" class="form-stack">
          <div class="field">
            <label class="field__label" for="pg-acc">账号</label>
            <select id="pg-acc" class="select" required>
              ${accountId && eligible.length && !eligible.some((a) => a.id === accountId)
                ? '<option value="">请重新选择</option>' : ''}
              ${eligible.length === 0
                ? '<option value="">无可用账号</option>'
                : eligible.map((a) => `<option value="${esc(a.id)}" ${a.id === selected?.id ? 'selected' : ''}>${esc(a.email || a.label)}${a.dispatchMode === 'share' && a.showActiveUsers ? ` (${a.activeUsers} 人使用)` : ''}</option>`).join('')}
            </select>
          </div>
          <div class="field">
            <label class="field__label" for="pg-dev">设备</label>
            <select id="pg-dev" class="select" required>
              ${deviceId && eligibleDevices.length && !eligibleDevices.some((d) => d.id === deviceId)
                ? '<option value="">请重新选择</option>' : ''}
              ${eligibleDevices.length === 0
                ? '<option value="">无可用设备</option>'
                : eligibleDevices.map((d) => {
                  const cnt = grantCount.get(d.id) || 0;
                  const extra = cnt > 0 ? ` · 已有 ${cnt}` : '';
                  return `<option value="${esc(d.id)}" ${d.id === deviceId ? 'selected' : ''}>${esc(d.name)} (${d.online ? '在线' : '离线'}${extra})</option>`;
                }).join('')}
            </select>
          </div>
          <div class="field">
            <span class="field__label">有效期</span>
            <div class="segmented" id="pg-term">
              <button type="button" class="segmented__item ${follow ? 'is-active' : ''}" data-term="follow">跟随号池到期</button>
              <button type="button" class="segmented__item ${follow ? '' : 'is-active'}" data-term="custom">自定义时长</button>
            </div>
            ${follow
              ? `<span class="field__hint">${!selected ? '请选择账号' : until ? `随号池于 ${esc(fmtDateTime(until))} 到期，续期后自动顺延` : '号池永久有效，授权长期有效直至收回'}</span>`
              : `<input id="pg-min" class="input num" type="number" min="1" max="43200" value="${minutes}" aria-label="时长（分钟）">
                 <span class="field__hint">单位：分钟，最长 30 天${until ? `；不会超过号池到期时间 ${esc(fmtDateTime(until))}` : ''}</span>`}
          </div>
          <div id="pg-err" class="form-error" hidden></div>
        </form>
      `,
      `<button type="button" class="btn" id="pg-cancel">取消</button>
       <button type="submit" form="pg-form" class="btn btn--primary" id="pg-submit" ${eligible.length && eligibleDevices.length ? '' : 'disabled'}>确认</button>`
    );
    const readMinutes = () => {
      const el = $('#pg-min');
      if (el) minutes = Number(el.value) || minutes;
    };
    $('#pg-cancel').addEventListener('click', closeModal);
    $('#pg-term').addEventListener('click', (e) => {
      const b = e.target.closest('[data-term]');
      if (!b || (b.dataset.term === 'follow') === follow || $('#pg-submit').dataset.origText) return;
      readMinutes();
      follow = b.dataset.term === 'follow';
      draw($('#pg-acc').value, $('#pg-dev').value);
    });
    $('#pg-acc').addEventListener('change', () => {
      readMinutes();
      draw($('#pg-acc').value, $('#pg-dev').value);
    });
    $('#pg-form').addEventListener('submit', async (e) => {
      e.preventDefault();
      const errEl = $('#pg-err');
      errEl.hidden = true;
      const btn = $('#pg-submit');
      setBusy(btn, true, '处理中…');
      try {
        const accountId = $('#pg-acc').value;
        const deviceId = $('#pg-dev').value;
        const current = state.context;
        const acc = current?.tenant.id === snap.tenant.id ? current.accounts.find((a) => a.id === accountId) : null;
        const kind = acc?.dispatchMode;
        if (!acc || (kind !== 'share' && kind !== 'lease') ||
            !current.devices.some((d) => d.id === deviceId && d.status === 'active')) {
          throw new Error('租户资源已变更，请重新选择账号和设备。');
        }
        await api.createGrant(follow
          ? { accountId, deviceId, kind, followPoolExpiry: true }
          : { accountId, deviceId, kind, minutes: Number($('#pg-min')?.value) || 60, followPoolExpiry: false });
        toast('授权分配成功', 'success');
        if (btn.isConnected) closeModal();
        await refresh(true);
      } catch (err) {
        errEl.textContent = err.message;
        errEl.hidden = false;
      } finally {
        setBusy(btn, false);
      }
    });
  }
  draw();
}

async function updateExclusivePreference(control) {
  const tenant = state.context?.tenant;
  if (tenant?.userKind !== 'exclusive' || state.exclusivePending.has(tenant.id)) return;
  const tenantId = state.snap.role === 'platform' ? tenant.id : undefined;
  const deviceId = control.dataset.exclusiveDevice;
  const pending = state.exclusivePending;
  const expected = state.exclusiveExpected;
  pending.add(tenant.id);
  const change = deviceId ? { deviceId, cardId: control.value } : { enabled: control.checked };
  expected.set(tenant.id, change);
  for (const el of document.querySelectorAll('[data-exclusive-device], [data-exclusive-auto-switch]')) {
    el.disabled = true;
  }
  let saved = false;
  try {
    if (deviceId) await api.setExclusiveCurrent(change.cardId, deviceId, tenantId);
    else await api.setExclusiveAutoSwitch(change.enabled, tenantId);
    saved = true;
  } catch (err) {
    expected.delete(tenant.id);
    if (pending === state.exclusivePending && state.context?.tenant.id === tenant.id) toast(err.message, 'error');
  } finally {
    // Enabling auto-switch can immediately select a different card. The
    // request already reported its own failure, so refresh quietly.
    const before = state.snap;
    await refresh(true);
    // Without a new snapshot keep showing the saved choice until one arrives.
    const stale = state.snap === before;
    // Logging out meanwhile replaced these; a new session owns them now.
    pending.delete(tenant.id);
    if (saved && stale) change.after = before;
    else expected.delete(tenant.id);
    if (pending === state.exclusivePending && state.context?.tenant.id === tenant.id) {
      render();
      // Disabling the control dropped focus; return to the same control.
      const content = $('#portal-content');
      if (!content.contains(document.activeElement)) {
        content.querySelector(deviceId ? `[data-exclusive-device="${CSS.escape(deviceId)}"]` : '[data-exclusive-auto-switch]')?.focus();
      }
      if (saved && stale) toast('已保存，页面数据暂时没有刷新，稍后会自动更新', 'info');
      else if (saved && deviceId) {
        const online = state.snap.devices.find((d) => d.id === deviceId)?.online;
        toast(online ? '已保存这台电脑的账号选择' : '已保存账号选择，这台电脑联网后同步', 'success');
      }
    }
  }
}

$('#portal-content').addEventListener('change', (e) => {
  if (e.target.matches('[data-exclusive-auto-switch], [data-exclusive-device]')) updateExclusivePreference(e.target);
});

$('#portal-content').addEventListener('click', async (e) => {
  const snap = state.context;
  if (!snap) return;
  const act = e.target.closest('[data-p-action]');
  if (act) {
    if (act.dataset.pAction === 'grant') openGrantModal();
    else if (act.dataset.pAction === 'swap') openSwapModal();
    return;
  }
  const assignBtn = e.target.closest('[data-p-assign]');
  if (assignBtn) {
    if (snap.accounts.some((a) => a.id === assignBtn.dataset.pAssign)) openGrantModal(assignBtn.dataset.pAssign);
    return;
  }
  const rotBtn = e.target.closest('[data-p-rotate]');
  if (rotBtn) {
    if (!snap.grants.some((g) => g.id === rotBtn.dataset.pRotate && g.kind === 'share')) return;
    setBusy(rotBtn, true, '换号中');
    try {
      await api.rotateGrant(rotBtn.dataset.pRotate);
      toast('已切换至其他可用账号', 'success');
      await refresh(true);
    } catch (err) {
      if (err.status === 401) return;
      toast(err.message, 'error');
    } finally {
      setBusy(rotBtn, false);
    }
    return;
  }
  const relBtn = e.target.closest('[data-p-release]');
  if (relBtn) {
    const gid = relBtn.dataset.pRelease;
    const grant = snap.grants.find((g) => g.id === gid);
    if (!grant) return;
    const isLease = grant.kind === 'lease';
    openModal(
      isLease ? '归还租约' : '收回授权',
      `<p>${isLease ? '通知设备回传凭据并释放租约。' : '停止推送并清除该设备上的托管登录。'}</p><div id="pr-err" class="form-error" hidden></div>`,
      `<button type="button" class="btn" id="pr-cancel">取消</button>
       <button type="button" class="btn btn--danger" id="pr-ok">确认</button>`
    );
    $('#pr-cancel').addEventListener('click', closeModal);
    const errEl = $('#pr-err');
    $('#pr-ok').addEventListener('click', async (ev) => {
      const btn = ev.currentTarget;
      setBusy(btn, true, '处理中…');
      try {
        await api.releaseGrant(gid, false);
        toast(isLease ? '已通知设备归还租约' : '授权已收回', 'success');
        if (btn.isConnected) closeModal();
        await refresh(true);
      } catch (err) {
        errEl.textContent = err.message;
        errEl.hidden = false;
      } finally {
        setBusy(btn, false);
      }
    });
    return;
  }
  const revBtn = e.target.closest('[data-p-revoke]');
  if (revBtn) {
    const did = revBtn.dataset.pRevoke;
    if (!snap.devices.some((d) => d.id === did && d.status === 'active')) return;
    openModal(
      '吊销设备',
      `<p>立即断开连接并清除该设备上的托管登录，不可恢复。</p><div id="pv-err" class="form-error" hidden></div>`,
      `<button type="button" class="btn" id="pv-cancel">取消</button>
       <button type="button" class="btn btn--danger" id="pv-ok">吊销</button>`
    );
    $('#pv-cancel').addEventListener('click', closeModal);
    const errEl = $('#pv-err');
    $('#pv-ok').addEventListener('click', async (ev) => {
      const btn = ev.currentTarget;
      setBusy(btn, true, '吊销中…');
      try {
        await api.revokeDevice(did, '客户自助门户吊销');
        toast('设备已吊销', 'success');
        if (btn.isConnected) closeModal();
        await refresh(true);
      } catch (err) {
        errEl.textContent = err.message;
        errEl.hidden = false;
      } finally {
        setBusy(btn, false);
      }
    });
  }
});

// --- Client download ---

let downloadSeq = 0;

function downloadOptions(rel) {
  const mac = { label: 'macOS', arch: 'Apple Silicon / Intel 通用版', file: rel?.dmg, href: '/downloads/latest.dmg' };
  const windows = [
    { label: 'Windows x64', arch: 'Intel / AMD', file: rel?.windows?.amd64 },
    { label: 'Windows ARM64', arch: 'ARM64', file: rel?.windows?.arm64 },
  ];
  const platform = navigator.userAgentData?.platform || navigator.platform || navigator.userAgent;
  const options = /windows|^win/i.test(platform) ? [...windows, mac] : [mac, ...windows];
  return options.filter(option => option.file);
}

function renderDownloadBody(rel, options, index) {
  if (!options.length) {
    return `<div class="empty dl-empty">
      <span class="dl-empty__icon" aria-hidden="true"><svg class="icon"><use href="#i-laptop"></use></svg></span>
      <div class="empty__title">暂未发布安装包，请联系管理员</div>
    </div>`;
  }
  const { label, arch, file, href } = options[index];
  const mac = label === 'macOS';
  const ext = mac ? 'dmg' : file.filename.split('.').pop().toLowerCase();
  const url = href || '/downloads/' + encodeURIComponent(file.filename);
  const published = rel.publishedAt ? fmtDate(rel.publishedAt) : '';
  return `<div class="dl">
    ${options.length > 1 ? `<div class="segmented dl-options" role="group" aria-label="选择系统与架构">
      ${options.map((option, i) => `<button type="button" class="segmented__item${i === index ? ' is-active' : ''}"
        data-dl-index="${i}" aria-pressed="${i === index}">${option.label}</button>`).join('')}
    </div>` : ''}
    <div class="dl-hero">
      <span class="brand-mark brand-mark--lg" aria-hidden="true"><svg class="brand-mark__glyph"><use href="#i-brand"></use></svg></span>
      <div class="dl-hero__text">
        <div class="dl-hero__title">Oliver ACCTS for ${label}</div>
        <div class="dl-hero__badges">
          <span class="badge badge--brand num">v${esc(rel.version)}</span>
          <span class="badge badge--neutral">${arch}</span>
        </div>
        <div class="dl-hero__meta num">${esc(fmtBytes(file.size))}${published ? ` · ${esc(published)} 发布` : ''}</div>
      </div>
    </div>
    <a class="btn btn--primary btn--lg btn--block" href="${esc(url)}" download>
      <svg class="icon"><use href="#i-download"></use></svg><span>下载 ${label} (.${esc(ext)})</span>
    </a>
    ${rel.notes ? `<div class="dl-section">
      <div class="dl-label">更新说明</div>
      <p class="dl-notes">${esc(rel.notes)}</p>
    </div>` : ''}
    <ol class="dl-steps">
      ${mac ? `<li>打开安装包，将应用拖入「应用程序」</li>
      <li>打开后使用当前账号密码登录，后续支持应用内增量更新</li>` : `
      <li>${ext === 'zip' ? '解压下载的文件，运行 Oliver ACCTS' : '双击下载的文件，按提示操作'}</li>
      <li>打开客户端，使用当前账号密码登录</li>`}
    </ol>
    <div class="dl-sha">
      <span class="dl-label">SHA-256</span>
      <code class="dl-sha__value mono" title="${esc(file.sha256)}">${esc(file.sha256)}</code>
      <button type="button" class="btn btn--sm" id="dl-copy-sha">复制</button>
    </div>
  </div>`;
}

async function openDownloadModal() {
  const seq = ++downloadSeq;
  openModal('客户端下载', '<div class="dl-loading muted">正在获取版本信息…</div>', '', { compact: true });
  let rel = null;
  try {
    rel = await api.latestRelease();
  } catch (err) {
    if (err.status !== 404 && seq === downloadSeq && modal.open) {
      $('#pm-body').innerHTML = `<div class="form-error">${esc(err.message || '无法获取版本信息')}</div>`;
      return;
    }
  }
  if (seq !== downloadSeq || !modal.open || $('#pm-title').textContent !== '客户端下载') return;
  const options = downloadOptions(rel);
  const body = $('#pm-body');
  function select(index) {
    body.innerHTML = renderDownloadBody(rel, options, index);
    body.querySelectorAll('[data-dl-index]').forEach(button => {
      button.addEventListener('click', () => {
        select(Number(button.dataset.dlIndex));
        $('[aria-pressed="true"]', body).focus();
      });
    });
    $('#dl-copy-sha', body)?.addEventListener('click', async () => {
      const ok = await copyText(options[index].file.sha256);
      toast(ok ? '已复制 SHA-256' : '复制失败，请手动选择', ok ? 'success' : 'error');
    });
  }
  select(0);
}

document.addEventListener('click', (e) => {
  if (e.target.closest('[data-open-download]')) openDownloadModal();
});


// --- Observed token usage (tenant-scoped; never platform totals or upstream quota %) ---

const PU_BY = { device: '设备', model: '模型', account: '账号' };
const PU_STATE_ORDER = { degraded: 0, partial: 1, unsupported: 2, paused_by_server: 3, active: 4 };

function puAbort() {
  const u = state.usage;
  u.controller?.abort();
  u.breakdownController?.abort();
  u.controller = null;
  u.breakdownController = null;
}

// Scope params: every usage request names an explicit tenant. A tenant
// session is additionally scoped by the server; naming the tenant anyway means
// that if another tab swaps the shared cookie for an admin session, the
// request still returns only this tenant's usage, never platform-wide totals.
// With no known tenant (or a platform session without a selected tenant) no
// usage request is made at all and the section stays hidden.
function puScope() {
  const src = state.snap;
  if (!src || !state.context) return null;
  const tid = src.role === 'platform'
    ? (state.selectedTenantId || '')
    : (state.selectedTenantId || src.tenantId || '');
  if (!tid || (state.context.tenant?.id && state.context.tenant.id !== tid)) return null;
  return { key: `${src.role}:${tid}`, params: { tenantId: tid } };
}

function puBaseParams() {
  const scope = puScope();
  if (!scope) return null;
  const u = state.usage;
  const win = u.window || usageRange(u.days);
  return { from: win.from, to: win.to, tz: USAGE_TZ, includeEstimated: false, ...scope.params };
}

function puError(err) {
  return `<div class="usage-section-error">加载失败：${esc(err?.message || '未知错误')}</div>`;
}

let budgetRequest;
const seenBudgetWarnings = new Map();
function resetPortalBudgets() {
  budgetRequest?.abort();
  budgetRequest = null;
  seenBudgetWarnings.clear();
  const section = $('#portal-budgets');
  section.hidden = true;
  section.replaceChildren();
}

// Refresh current balances independently of the historic usage range. Do not
// keep a balance or an account name visible across a tenant/session switch.
async function syncPortalBudgets(scope) {
  const section = $('#portal-budgets');
  if (section.dataset.scope !== scope?.key) resetPortalBudgets();
  if (!scope || budgetRequest) return;
  section.dataset.scope = scope.key;
  const controller = new AbortController();
  budgetRequest = controller;
  try {
    const res = await api.budgets(scope.params.tenantId, { signal: controller.signal });
    if (controller.signal.aborted || scope.key !== puScope()?.key) return;
    const html = renderPortalBudgets(res, state.context);
    section.innerHTML = html;
    section.hidden = !html;
    if (state.context.mode === 'pool_managed') {
      const reason = managedStopReason(res, state.context);
      const empty = $('#managed-empty');
      if (empty) empty.textContent = reason || '暂未分配账号';
      const swap = $('[data-p-action="swap"]');
      if (swap && state.context.accounts[0]?.dispatchMode === 'share') {
        swap.disabled = Boolean(reason);
        swap.textContent = reason || '申请换号';
      }
    }
    if (state.snap.role === 'tenant' && res.enabled !== false) {
      for (const message of budgetWarnings(res, state.context, seenBudgetWarnings)) toast(message);
    }
  } catch (err) {
    if (controller.signal.aborted || err.status === 401) return;
    section.innerHTML = '<div class="budget-notice">暂时无法核对个人额度，请稍后刷新。</div>';
    section.hidden = false;
  } finally {
    if (budgetRequest === controller) budgetRequest = null;
  }
}

// Called after every portal render: shows the section and (re)loads when the scope changes.
function syncPortalUsage() {
  const section = $('#portal-usage');
  const scope = puScope();
  syncPortalBudgets(scope);
  section.hidden = !scope;
  if (!scope) {
    puAbort();
    state.usage.key = null;
    return;
  }
  if (scope.key !== state.usage.key) {
    state.usage.key = scope.key;
    for (const id of ['#pu-summary', '#pu-trend', '#pu-breakdown', '#pu-devices']) {
      $(id).innerHTML = '<div class="usage-loading">加载中…</div>';
    }
    loadPortalUsage();
  }
}

function resetPortalUsage() {
  puAbort();
  state.usage.key = null;
  state.usage.window = null;
  $('#portal-usage').hidden = true;
  for (const id of ['#pu-summary', '#pu-trend', '#pu-breakdown', '#pu-devices']) $(id).replaceChildren();
}

function syncPortalUsageControls() {
  const u = state.usage;
  for (const btn of document.querySelectorAll('#pu-range [data-pu-range]')) {
    const active = Number(btn.dataset.puRange) === u.days;
    btn.classList.toggle('is-active', active);
    btn.setAttribute('aria-selected', String(active));
  }
  for (const btn of document.querySelectorAll('#pu-by [data-pu-by]')) {
    const active = btn.dataset.puBy === u.by;
    btn.classList.toggle('is-active', active);
    btn.setAttribute('aria-selected', String(active));
  }
  $('#pu-sub').textContent = `近 ${u.days} 个自然日 · 北京时间 · 按日`;
}

async function loadPortalUsage() {
  const u = state.usage;
  const scope = puScope();
  if (!scope) return;
  u.controller?.abort();
  const controller = new AbortController();
  u.controller = controller;
  u.window = usageRange(u.days);
  const win = u.window;
  const base = puBaseParams();
  if (!base) return;
  const opts = { signal: controller.signal };
  syncPortalUsageControls();
  loadPortalBreakdown();

  const slots = ['#pu-summary', '#pu-trend', '#pu-devices'];
  for (const id of slots) $(id).classList.add('is-stale');
  const [summary, series, devices] = await Promise.allSettled([
    // The legacy estimate is requested only to disclose it separately; it never joins the formal total.
    api.usageSummary({ ...base, includeEstimated: true }, opts),
    api.usageSeries({ ...base, granularity: win.granularity }, opts),
    api.usageDevices(scope.params, opts),
  ]);
  if (u.controller !== controller || controller.signal.aborted) return;
  u.controller = null;
  for (const id of slots) $(id).classList.remove('is-stale');
  if ([summary, series, devices].some((r) => r.status === 'rejected' && r.reason?.status === 401)) return;

  renderPortalUsageSummary(summary);
  $('#pu-trend').innerHTML = series.status === 'fulfilled'
    ? renderUsageTrendSVG(series.value?.points, {
      granularity: series.value?.granularity || win.granularity,
      showEstimated: false,
      buckets: win.buckets,
      height: 200,
    })
    : puError(series.reason);
  renderPortalUsageDevices(devices);
}

function renderPortalUsageSummary(res) {
  const slot = $('#pu-summary');
  if (res.status === 'rejected') {
    slot.innerHTML = puError(res.reason);
    return;
  }
  const s = res.value || {};
  const f = usageTotals(s.formal);
  const e = usageTotals(s.estimated);
  const cell = (label, v, hint) => `<div class="quota-card">
      <div class="quota-card__top">
        <span class="quota-card__label">${label}</span>
        <span class="quota-card__num" title="${esc(fmtExactInt(v))}">${esc(fmtTokens(v))}</span>
      </div>
      <span class="quota-card__hint">${hint}</span>
    </div>`;
  slot.innerHTML = `
    <section class="quota-cards usage-portal__cards">
      ${cell('已观测总 Token（正式）', f.observedTotal, '输入 + 输出')}
      ${cell('输入', f.input, `非缓存 ${esc(fmtTokens(f.nonCachedInput))} · 缓存命中 ${esc(fmtTokens(f.cachedInput))}`)}
      ${cell('输出（含推理）', f.output, `其中推理 ${esc(fmtTokens(f.reasoningOutput))}`)}
      <div class="quota-card">
        <div class="quota-card__top">
          <span class="quota-card__label">请求次数</span>
          <span class="quota-card__num">${esc(fmtExactInt(f.eventCount))}</span>
        </div>
        <span class="quota-card__hint">${s.enabled === false ? '平台已暂停统计' : '已验证归属的请求'}</span>
      </div>
    </section>
    ${e.observedTotal > 0
      ? `<div class="usage-est-pill"><span class="badge badge--neutral" title="${esc(fmtExactInt(e.observedTotal))}">另含旧版 Codex 估算 ${esc(fmtTokens(e.observedTotal))}（未计入正式总数）</span></div>`
      : ''}
  `;
}

async function loadPortalBreakdown() {
  const u = state.usage;
  const slot = $('#pu-breakdown');
  const base = puBaseParams();
  if (!base) return;
  u.breakdownController?.abort();
  const controller = new AbortController();
  u.breakdownController = controller;
  const by = u.by;
  syncPortalUsageControls();
  slot.classList.add('is-stale');
  try {
    const res = await api.usageBreakdown({ ...base, by }, { signal: controller.signal });
    if (u.breakdownController !== controller) return;
    slot.innerHTML = renderPortalBreakdown(res, by);
  } catch (err) {
    if (u.breakdownController !== controller || err.status === 401) return;
    slot.innerHTML = puError(err);
  } finally {
    if (u.breakdownController === controller) {
      u.breakdownController = null;
      slot.classList.remove('is-stale');
    }
  }
}

function renderPortalBreakdown(res, by) {
  const dim = PU_BY[by] || '设备';
  const rows = (res?.rows || [])
    .map((r) => ({ ...r, f: usageTotals(r.formal) }))
    .filter((r) => r.f.observedTotal > 0 || r.f.eventCount > 0)
    .sort((a, b) => b.f.observedTotal - a.f.observedTotal);
  if (!rows.length) return '<div class="empty"><div class="empty__title">所选范围内暂无记录</div></div>';
  const total = rows.reduce((n, r) => n + r.f.observedTotal, 0);
  const num = (v, sub = '') => `<td class="usage-num" title="${esc(fmtExactInt(v))}">${esc(fmtTokens(v))}${sub ? `<div class="cell-sub">${sub}</div>` : ''}</td>`;
  return `<div class="table-wrap"><table>
    <thead><tr>
      <th>${dim}</th>
      <th class="usage-num">正式总 Token</th>
      <th class="usage-num">输入（非缓存 / 缓存命中）</th>
      <th class="usage-num">输出（含推理）</th>
      <th class="usage-num">请求次数</th>
    </tr></thead>
    <tbody>
      ${rows.map((r) => {
        const name = r.label || (r.deleted ? `已删除${dim}` : r.key || '—');
        const share = total > 0 ? `占 ${((r.f.observedTotal / total) * 100).toFixed(1)}%` : '';
        return `<tr>
          <td>
            <div class="cell-main ${by === 'model' ? 'mono' : ''}">${esc(name)}</div>
            ${r.subLabel ? `<div class="cell-sub">${esc(r.subLabel)}</div>` : ''}
            ${r.deleted ? '<div class="usage-flags"><span class="badge badge--neutral">已删除</span></div>' : ''}
          </td>
          ${num(r.f.observedTotal, esc(share))}
          ${num(r.f.input, `${esc(fmtTokens(r.f.nonCachedInput))} / ${esc(fmtTokens(r.f.cachedInput))}`)}
          ${num(r.f.output, r.f.reasoningOutput ? `推理 ${esc(fmtTokens(r.f.reasoningOutput))}` : '')}
          <td class="usage-num">${esc(fmtExactInt(r.f.eventCount))}</td>
        </tr>`;
      }).join('')}
    </tbody>
  </table></div>`;
}

function renderPortalUsageDevices(res) {
  const slot = $('#pu-devices');
  if (res.status === 'rejected') {
    slot.innerHTML = puError(res.reason);
    return;
  }
  const list = (res.value?.devices || []).filter((d) => !d.deleted).sort((a, b) =>
    (PU_STATE_ORDER[a.collectionState] ?? -1) - (PU_STATE_ORDER[b.collectionState] ?? -1));
  if (!list.length) {
    slot.innerHTML = '<div class="usage-portal__empty">暂无设备上报采集状态。使用平台托管账号并保持客户端运行后显示。</div>';
    return;
  }
  slot.innerHTML = `<div class="usage-device-list">${list.map(renderUsageDeviceChip).join('')}</div>`;
}

$('#portal-usage').addEventListener('click', (e) => {
  const u = state.usage;
  const rangeBtn = e.target.closest('[data-pu-range]');
  if (rangeBtn) {
    const days = Number(rangeBtn.dataset.puRange);
    if (days !== u.days) {
      u.days = days;
      loadPortalUsage();
    }
    return;
  }
  const byBtn = e.target.closest('[data-pu-by]');
  if (byBtn && byBtn.dataset.puBy !== u.by) {
    u.by = byBtn.dataset.puBy;
    loadPortalBreakdown();
  }
});

boot();
