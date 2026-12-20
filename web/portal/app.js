import { api, createStatePoller, setUnauthorizedHandler } from '../api.js';
import {
  esc,
  fmtDateTime,
  fmtRelative,
  fmtRemaining,
  portalDispatchModeMeta,
  portalAccountModeMeta,
  portalGrantKindMeta,
  grantStatusMeta,
  renderQuotaMini,
  createToaster,
  setBusy,
  portalHealthMeta,
  swapStatusMeta,
} from '../format.js';

const $ = (sel, root = document) => root.querySelector(sel);
const toast = createToaster($('#toast-region'));

const state = {
  snap: null,
  selectedTenantId: '',
  context: null,
  quotaRefreshing: false,
  quotaController: null,
};

const modal = $('#portal-modal');
function openModal(title, bodyHTML, footHTML = '') {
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

function returnToLogin() {
  poller.stop();
  closeModal();
  state.quotaController?.abort();
  state.quotaController = null;
  state.quotaRefreshing = false;
  state.snap = null;
  state.selectedTenantId = '';
  state.context = null;
  $('#portal-content').replaceChildren();
  $('#portal-tenant-select').replaceChildren();
  $('#portal-tenant-name').textContent = '';
  $('#portal-tenant-meta').textContent = '';
  $('#portal-login-error').hidden = true;
  const user = $('#portal-user');
  if (user) user.value = '';
  const key = $('#portal-key');
  key.type = 'password';
  key.value = '';
  showView('login');
  (user || key).focus();
}

setUnauthorizedHandler(() => {
  if (!$('#portal-login').hidden) return;
  returnToLogin();
  toast('会话已过期，请重新登录', 'error');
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
    await api.loginCredentials(username, password);
    $('#portal-key').value = '';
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
  if (!state.snap || !state.context?.accounts?.length) return;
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
  showView('app');
  render();
  poller.start();
  triggerPortalQuotaRefresh(false);
}

$('#btn-portal-refresh').addEventListener('click', async () => {
  const btn = $('#btn-portal-refresh');
  setBusy(btn, true);
  await triggerPortalQuotaRefresh(true);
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

function tenantContext(source, tenant) {
  const pools = new Set(tenant.poolIds);
  const mode = tenant.accessMode || 'pool_free';
  const target = mode === 'single' ? tenant.singleAccountId : tenant.currentAccountId;
  const shownPools = new Set((source.pools || []).filter((p) => p.showActiveUsers && pools.has(p.id)).map((p) => p.id));
  let accounts = mode === 'pool_free'
    ? source.accounts.filter((a) => a.poolIds?.some((id) => pools.has(id)))
    : source.accounts.filter((a) => a.id === target);
  if (source.role === 'platform') {
    // Mirror the tenant-side visibility rule when previewing.
    accounts = accounts.map((a) => ({ ...a, showActiveUsers: mode !== 'single' && a.poolIds?.some((id) => shownPools.has(id)) }));
  }
  const swapRequests = (source.swapRequests || []).filter((r) => r.tenantId === tenant.id);
  return {
    tenant,
    mode,
    swapRequests,
    pendingSwap: swapRequests.some((r) => r.status === 'pending'),
    agentEndpoint: source.agentEndpoint,
    accounts,
    devices: source.devices.filter((d) => d.tenantId === tenant.id),
    grants: source.grants.filter((g) => g.tenantId === tenant.id),
    auditLogs: source.auditLogs.filter((log) => log.tenantId === tenant.id),
  };
}

function render() {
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
  $('#portal-tenant-name').textContent = tenant ? tenant.name : 'Oliver ACCTS';
  $('#portal-tenant-meta').textContent = tenant
    ? `${tenant.planName}${tenant.expiresAt ? ` · 至 ${fmtDateTime(tenant.expiresAt)}` : ''}`
    : '';
  const content = $('#portal-content');
  if (!tenant) {
    content.innerHTML = `
      <section class="panel empty">
        <h2 class="empty__title">暂无可用租户</h2>
        ${isPlatform ? '<a class="btn btn--primary" href="../">前往控制台</a>' : ''}
      </section>`;
    return;
  }
  const snap = state.context;
  const grantsByDev = new Map();
  for (const g of snap.grants) {
    if (!grantsByDev.has(g.deviceId)) grantsByDev.set(g.deviceId, []);
    grantsByDev.get(g.deviceId).push(g);
  }
  const online = snap.devices.filter((d) => d.status === 'active' && d.online).length;

  const quotaHTML = renderQuotaCards(tenant, online, snap.mode !== 'pool_free');
  const accountsHTML = snap.mode === 'pool_free' ? `
    <section class="panel">
      <div class="panel__head">
        <h2 class="panel__title">可用账号</h2>
        <button type="button" class="btn btn--primary btn--sm" data-p-action="grant">分配授权</button>
      </div>
      ${snap.accounts.length === 0
        ? `<div class="empty"><div class="empty__title">暂无可用账号</div></div>`
        : `<div class="portal-account-grid">
            ${snap.accounts.map((a) => {
              const dm = portalDispatchModeMeta(a.dispatchMode);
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
                    <div class="cell-main">${esc(a.label)}</div>
                    <div class="cell-sub">${esc(a.planType || 'ChatGPT')}${a.showActiveUsers && a.dispatchMode === 'share' ? ` · ${a.activeUsers} 人使用` : ''}</div>
                  </div>
                  <div class="cell-badges">
                    <span class="badge ${dm.cls}">${esc(dm.label)}</span>
                    ${a.mode !== 'idle' || !a.dispatchMode ? `<span class="badge ${mm.cls}">${esc(mm.label)}</span>` : ''}
                    ${hm ? `<span class="badge ${hm.cls}">${esc(hm.label)}</span>` : ''}
                  </div>
                </div>
                ${renderQuotaMini(a.quota, state.quotaRefreshing && !a.quota)}
                <div class="acc-tile__foot">
                  <span class="muted">${a.atExpiresAt ? esc(fmtRemaining(a.atExpiresAt)) : '正常'}</span>
                  <button type="button" class="btn btn--sm" data-p-assign="${esc(a.id)}" ${canAssign ? '' : 'disabled'}>分配</button>
                </div>
              </div>`;
            }).join('')}
          </div>`}
    </section>

` : renderMyAccount(snap);
  const grantsHTML = snap.mode === 'pool_free' ? `
    <section class="panel">
      <div class="panel__head">
        <h2 class="panel__title">生效授权</h2>
      </div>
      ${snap.grants.length === 0
        ? `<div class="empty"><div class="empty__title">暂无授权</div></div>`
        : `<div class="table-wrap"><table>
            <thead><tr><th>设备</th><th>账号</th><th>模式 / 状态</th><th>剩余</th><th class="actions-heading">操作</th></tr></thead>
            <tbody>
              ${snap.grants.map((g) => `<tr>
                <td>
                  <div class="cell-main cell-status">
                    <span class="dot ${g.deviceOnline ? 'dot--online' : 'dot--offline'}"></span>
                    <span>${esc(g.deviceName)}</span>
                  </div>
                </td>
                <td><div class="cell-main">${esc(g.accountLabel)}</div><div class="cell-sub">${esc(g.accountEmail)}</div></td>
                <td>
                  <span class="badge ${portalGrantKindMeta(g.kind).cls}">${portalGrantKindMeta(g.kind).label}</span>
                  <span class="badge ${grantStatusMeta(g.status).cls}">${esc(grantStatusMeta(g.status).label)}</span>
                </td>
                <td class="num">${esc(fmtRemaining(g.endsAt))}</td>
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
      ${snap.devices.length === 0
        ? `<div class="empty"><div class="empty__title">暂无设备</div><div class="empty__desc">在客户端使用账号密码登录。</div></div>`
        : `<div class="table-wrap"><table>
            <thead><tr><th>设备</th><th>状态</th><th>环境</th><th>授权</th><th class="actions-heading">操作</th></tr></thead>
            <tbody>
              ${snap.devices.map((d) => {
                const devGrants = grantsByDev.get(d.id) || [];
                const activeG = devGrants.find((x) => x.status !== 'standby') || null;
                const standbyCount = devGrants.filter((x) => x.status === 'standby').length;
                const ai = d.appInfo || {};
                const envStr = [ai.desktopAppName && `${ai.desktopAppName} ${ai.desktopAppVersion || ''}`.trim(), ai.codexCliVersion && `CLI ${ai.codexCliVersion}`].filter(Boolean).join(' · ');
                const dotCls = d.status === 'revoked' ? 'dot--revoked' : d.online ? 'dot--online' : 'dot--offline';
                return `<tr>
                  <td><div class="cell-main">${esc(d.name)}</div><div class="cell-sub">${esc(d.os || '?')}/${esc(d.arch || '?')}</div></td>
                  <td><span class="dot ${dotCls}"></span> ${d.status === 'revoked' ? '已吊销' : d.online ? '在线' : `离线 (${fmtRelative(d.lastSeenAt)})`}</td>
                  <td>${envStr ? esc(envStr) : '<span class="muted">—</span>'}</td>
                  <td>${activeG ? `${esc(activeG.accountLabel)}${standbyCount > 0 ? ` · +${standbyCount}` : ''}` : standbyCount > 0 ? `<span class="muted">待命 ${standbyCount}</span>` : '<span class="muted">—</span>'}</td>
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
  const swapsHTML = snap.mode === 'pool_managed' ? renderSwapHistory(snap) : '';
  const logsHTML = `
    <section class="panel">
      <div class="panel__head">
        <h2 class="panel__title">最近记录</h2>
      </div>
      ${snap.auditLogs.length === 0
        ? `<div class="empty"><div class="empty__title">暂无记录</div></div>`
        : `<div class="table-wrap"><table>
            <thead><tr><th>时间</th><th>操作</th><th>详情</th></tr></thead>
            <tbody>
              ${snap.auditLogs.slice(0, 20).map((l) => `<tr>
                <td class="num muted">${esc(fmtDateTime(l.at))}</td>
                <td class="cell-main">${esc(l.action)}</td>
                <td>${esc(l.detail)}</td>
              </tr>`).join('')}
            </tbody>
          </table></div>`}
    </section>
`;
  content.innerHTML = quotaHTML + accountsHTML + grantsHTML + devicesHTML + swapsHTML + logsHTML;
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
          <span class="quota-card__num">${tenant.activeDevices} / ${tenant.maxDevices}</span>
        </div>
        <progress class="meter meter--brand" max="100" value="${pct(tenant.activeDevices, tenant.maxDevices)}"></progress>
        <span class="field__hint">在线 ${online}</span>
      </div>
      ${compact ? '' : `<div class="quota-card">
        <div class="quota-card__top">
          <span class="quota-card__label">A 模式</span>
          <span class="quota-card__num">${tenant.activeShared}</span>
        </div>
      </div>
      <div class="quota-card">
        <div class="quota-card__top">
          <span class="quota-card__label">B 模式</span>
          <span class="quota-card__num">${tenant.activeLeases}</span>
        </div>
      </div>`}
    </section>

`;
}

function renderMyAccount(snap) {
  const a = snap.accounts[0];
  const managed = snap.mode === 'pool_managed';
  const swapBtn = managed
    ? (snap.pendingSwap
      ? '<button type="button" class="btn btn--sm" disabled>换号审批中</button>'
      : '<button type="button" class="btn btn--primary btn--sm" data-p-action="swap">申请换号</button>')
    : '';
  if (!a) {
    return `<section class="panel">
      <div class="panel__head"><h2 class="panel__title">我的账号</h2>${swapBtn}</div>
      <div class="empty"><div class="empty__title">暂未分配账号</div></div>
    </section>`;
  }
  const dm = portalDispatchModeMeta(a.dispatchMode);
  const hm = portalHealthMeta(a.healthStatus);
  return `<section class="panel">
    <div class="panel__head"><h2 class="panel__title">我的账号</h2>${swapBtn}</div>
    <div class="portal-account-grid">
      <div class="acc-tile">
        <div class="acc-tile__head">
          <div>
            <div class="cell-main">${esc(a.label)}</div>
            <div class="cell-sub">${esc(a.planType || 'ChatGPT')}${a.showActiveUsers && a.dispatchMode === 'share' ? ` · ${a.activeUsers} 人使用` : ''}</div>
          </div>
          <div class="cell-badges">
            <span class="badge ${dm.cls}">${esc(dm.label)}</span>
            ${hm ? `<span class="badge ${hm.cls}">${esc(hm.label)}</span>` : ''}
          </div>
        </div>
        ${renderQuotaMini(a.quota, state.quotaRefreshing && !a.quota)}
        ${a.healthStatus === 'rate_limited' && a.rateLimitResetAt ? `<div class="acc-tile__foot"><span class="muted">${esc(fmtRemaining(a.rateLimitResetAt))}</span></div>` : ''}
      </div>
    </div>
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
  const preAcc = snap.accounts.find((a) => a.id === preselectAccountId);
  let kind = preAcc?.dispatchMode === 'lease' ? 'lease' : 'share';
  let minutes = 1440;

  function draw(accountId = preselectAccountId, deviceId = '') {
    const eligible = snap.accounts.filter((a) => {
      if (a.refreshOwner !== 'server' || isBlockedHealth(a.healthStatus)) return false;
      if (kind === 'share') return a.dispatchMode === 'share' && (a.mode === 'idle' || a.mode === 'shared');
      return a.dispatchMode === 'lease' && a.mode === 'idle' && a.hasRefreshToken;
    });
    const eligibleDevices = snap.devices.filter((d) => d.status === 'active' && (kind === 'share' || !leased.has(d.id)));
    openModal(
      '分配授权',
      `
        <form id="pg-form" class="form-stack">
          <div class="field">
            <span class="field__label">模式</span>
            <div class="segmented" id="pg-kind">
              <button type="button" class="segmented__item ${kind === 'share' ? 'is-active' : ''}" data-k="share">A 模式</button>
              <button type="button" class="segmented__item ${kind === 'lease' ? 'is-active' : ''}" data-k="lease">B 模式</button>
            </div>
          </div>
          <div class="field">
            <label class="field__label" for="pg-acc">账号</label>
            <select id="pg-acc" class="select" required>
              ${accountId && eligible.length && !eligible.some((a) => a.id === accountId)
                ? '<option value="">请重新选择</option>' : ''}
              ${eligible.length === 0
                ? '<option value="">无可用账号</option>'
                : eligible.map((a) => `<option value="${esc(a.id)}" ${a.id === accountId ? 'selected' : ''}>${esc(a.label)}${kind === 'share' ? ` (${a.activeUsers} 人使用)` : ''}</option>`).join('')}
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
            <label class="field__label" for="pg-min">时长（分钟）</label>
            <input id="pg-min" class="input num" type="number" min="1" max="43200" value="${minutes}">
          </div>
          <div id="pg-err" class="form-error" hidden></div>
        </form>
      `,
      `<button type="button" class="btn" id="pg-cancel">取消</button>
       <button type="submit" form="pg-form" class="btn btn--primary" id="pg-submit" ${eligible.length && eligibleDevices.length ? '' : 'disabled'}>确认</button>`
    );
    $('#pg-cancel').addEventListener('click', closeModal);
    $('#pg-kind').addEventListener('click', (e) => {
      const b = e.target.closest('[data-k]');
      if (!b || b.dataset.k === kind || $('#pg-submit').dataset.origText) return;
      kind = b.dataset.k;
      minutes = Number($('#pg-min').value);
      draw($('#pg-acc').value || accountId, $('#pg-dev').value);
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
        if (current?.tenant.id !== snap.tenant.id ||
            !current.accounts.some((a) => a.id === accountId) ||
            !current.devices.some((d) => d.id === deviceId && d.status === 'active')) {
          throw new Error('租户资源已变更，请重新选择账号和设备。');
        }
        await api.createGrant({
          accountId,
          deviceId,
          kind,
          minutes: Number($('#pg-min').value) || 60,
        });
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

boot();
