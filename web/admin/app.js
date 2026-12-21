import { api, createStatePoller, setUnauthorizedHandler } from '../api.js';
import {
  esc,
  fmtDateTime,
  fmtRelative,
  deviceStatusText,
  fmtRemaining,
  fmtDate,
  fmtPoolExpiry,
  endOfLocalDayISO,
  shortID,
  dispatchModeMeta,
  accountModeMeta,
  grantKindMeta,
  grantStatusMeta,
  eventKindLabel,
  fmtOwner,
  renderQuotaMini,
  safeOAuthURL,
  copyText,
  createToaster,
  setBusy,
  healthMeta,
  accessModeLabel,
  probeLevelLabel,
  swapStatusMeta,
  swapSourceLabel,
} from '../format.js';

const $ = (sel, root = document) => root.querySelector(sel);
const toast = createToaster($('#toast-region'));

const state = {
  snap: null,
  tab: 'overview',
  accountFilter: 'all',
  accountSearch: '',
  auditSubTab: 'token',
  auditSearch: '',
  deviceFlowController: null,
  deviceFlowTimer: null,
  activeDeviceFlowId: null,
  quotaRefreshing: false,
  quotaController: null,
};

const modal = $('#modal');
const modalTitle = $('#modal-title');
const modalBody = $('#modal-body');
const modalFoot = $('#modal-foot');

let modalLocked = false;

function setModalLocked(locked) {
  modalLocked = locked;
  $('#modal-close').hidden = locked;
}

function openModal(title, bodyHTML, footHTML = '', { locked = false } = {}) {
  stopDeviceFlowPoll();
  setModalLocked(locked);
  modal.classList.remove('error-detail');
  modalTitle.textContent = title;
  modalBody.innerHTML = bodyHTML;
  modalBody.scrollTop = 0;
  modalFoot.innerHTML = footHTML;
  modalFoot.hidden = !footHTML;
  if (!modal.open) modal.showModal();
}

function closeModal() {
  if (modalLocked) return;
  stopDeviceFlowPoll();
  if (modal.open) modal.close();
  modalTitle.textContent = '';
  modalBody.replaceChildren();
  modalFoot.replaceChildren();
}

function cancelDeviceFlow(flowId) {
  if (!flowId) return;
  api.cancelDeviceLogin(flowId).catch((err) => {
    if (err.status !== 401 && state.snap) toast('服务端取消设备码登录失败，请检查网络', 'error');
  });
}

function stopDeviceFlowPoll(cancel = true) {
  const flowId = state.activeDeviceFlowId;
  state.activeDeviceFlowId = null;
  clearTimeout(state.deviceFlowTimer);
  state.deviceFlowTimer = null;
  state.deviceFlowController?.abort();
  state.deviceFlowController = null;
  if (cancel && flowId) cancelDeviceFlow(flowId);
}

$('#modal-close').addEventListener('click', closeModal);
modal.addEventListener('cancel', (e) => {
  e.preventDefault();
  closeModal();
});
modal.addEventListener('click', (e) => {
  if (e.target === modal) closeModal();
});

// --- Boot & Auth ---

function showView(name) {
  $('#view-boot').hidden = name !== 'boot';
  $('#view-login').hidden = name !== 'login';
  $('#view-app').hidden = name !== 'app';
}

// The console is for platform sessions only; ordinary users belong on the portal.
function leaveForPortal() {
  poller.stop();
  window.location.replace('/');
}

const poller = createStatePoller({
  canPoll: () => !document.hidden && !modal.open,
  onSnapshot(snap) {
    if (snap.role !== 'platform') {
      leaveForPortal();
      return;
    }
    if (state.snap.role !== snap.role || state.snap.tenantId !== snap.tenantId) {
      // Another tab changed the shared session. Discard stale forms and filters.
      resetWorkspace();
    }
    state.snap = snap;
    renderAll();
  },
  onError: (err) => toast(err.message || '刷新失败', 'error'),
});
const refreshState = poller.refresh;

function resetWorkspace() {
  setModalLocked(false);
  closeModal();
  state.quotaController?.abort();
  state.quotaController = null;
  state.quotaRefreshing = false;
  state.snap = null;
  state.tab = 'overview';
  state.accountFilter = 'all';
  state.accountSearch = '';
  state.auditSubTab = 'token';
  state.auditSearch = '';
  $('#workspace').replaceChildren();
  $('#sidebar').classList.remove('is-open');
  $('#sidebar-role').textContent = '';
  $('#page-meta').textContent = '';
  $('#page-meta').hidden = true;
}

async function triggerAutoQuotaRefresh(force = false) {
  if (!state.snap || state.snap.role !== 'platform' || !state.snap.accounts?.length) return;
  if (state.quotaRefreshing && !force) return;
  state.quotaController?.abort();
  const controller = new AbortController();
  state.quotaController = controller;
  state.quotaRefreshing = true;
  const statusEl = $('#acc-quota-status');
  if (statusEl) {
    statusEl.textContent = '额度刷新中…';
    statusEl.hidden = false;
  }
  try {
    const res = await api.checkAllUsage(force, { signal: controller.signal, timeoutMs: 30000 });
    if (controller.signal.aborted) return;
    if (res && (res.checked > 0 || force)) {
      await refreshState(true);
    }
  } catch {
    // Non-blocking background refresh; manual 测额 still reports specific errors.
  } finally {
    if (state.quotaController === controller) {
      state.quotaController = null;
      state.quotaRefreshing = false;
      const el = $('#acc-quota-status');
      if (el) {
        el.textContent = '';
        el.hidden = true;
      }
      if (state.tab === 'accounts' && state.snap) renderAccountTable(state.snap);
    }
  }
}

let loginMode = 'key';

function setLoginMode(mode) {
  loginMode = mode === 'account' ? 'account' : 'key';
  for (const btn of document.querySelectorAll('#login-mode [data-login-mode]')) {
    const active = btn.dataset.loginMode === loginMode;
    btn.classList.toggle('is-active', active);
    btn.setAttribute('aria-selected', String(active));
  }
  for (const el of document.querySelectorAll('#login-form [data-login-show]')) {
    el.hidden = el.dataset.loginShow !== loginMode;
  }
  $('#login-error').hidden = true;
}

function focusLogin() {
  (loginMode === 'key' ? $('#login-key') : ($('#login-user').value ? $('#login-pass') : $('#login-user'))).focus();
}

$('#login-mode').addEventListener('click', (e) => {
  const btn = e.target.closest('[data-login-mode]');
  if (!btn || btn.dataset.loginMode === loginMode) return;
  setLoginMode(btn.dataset.loginMode);
  focusLogin();
});

function returnToLogin() {
  poller.stop();
  resetWorkspace();
  $('#login-error').hidden = true;
  for (const id of ['#login-key', '#login-pass']) {
    const inp = $(id);
    inp.type = 'password';
    inp.value = '';
  }
  showView('login');
  focusLogin();
}

setUnauthorizedHandler(() => {
  if (!$('#view-login').hidden) return;
  returnToLogin();
  toast('会话已过期，请重新登录', 'error');
});

async function boot() {
  showView('boot');
  $('#boot-error').hidden = true;
  try {
    const snap = await api.state();
    if (snap.role !== 'platform') {
      leaveForPortal();
      return;
    }
    state.snap = snap;
    enterApp();
  } catch (err) {
    if (err.status === 401) return;
    $('#boot-error-msg').textContent = err.message || '无法连接到控制面服务';
    $('#boot-error').hidden = false;
  }
}

$('#btn-boot-retry').addEventListener('click', boot);

for (const [btnId, inputId] of [['#btn-toggle-key', '#login-key'], ['#btn-toggle-pass', '#login-pass']]) {
  $(btnId).addEventListener('click', () => {
    const inp = $(inputId);
    inp.type = inp.type === 'password' ? 'text' : 'password';
  });
}

$('#login-form').addEventListener('submit', async (e) => {
  e.preventDefault();
  const errEl = $('#login-error');
  const submitBtn = $('#login-submit');
  const key = $('#login-key').value.trim();
  const username = $('#login-user').value.trim();
  const password = $('#login-pass').value;
  errEl.hidden = true;
  if (loginMode === 'key' ? !key : (!username || !password)) {
    errEl.textContent = loginMode === 'key' ? '请输入管理密钥' : '请输入账号和密码';
    errEl.hidden = false;
    return;
  }
  setBusy(submitBtn, true, '正在验证…');
  try {
    const res = loginMode === 'key' ? await api.login(key) : await api.loginCredentials(username, password);
    $('#login-key').value = '';
    $('#login-pass').value = '';
    if (res?.role !== 'platform') {
      // A regular user signed in here: their session belongs to the portal.
      leaveForPortal();
      return;
    }
    const snap = await api.state();
    if (snap.role !== 'platform') {
      leaveForPortal();
      return;
    }
    state.snap = snap;
    enterApp();
  } catch (err) {
    errEl.textContent = err.message || '登录失败';
    errEl.hidden = false;
  } finally {
    setBusy(submitBtn, false);
  }
});

$('#btn-logout').addEventListener('click', async (e) => {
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

function enterApp() {
  showView('app');
  renderAll();
  poller.start();
  if (state.tab === 'accounts') triggerAutoQuotaRefresh(false);
}

$('#btn-refresh').addEventListener('click', async () => {
  const btn = $('#btn-refresh');
  setBusy(btn, true);
  if (state.tab === 'accounts' && state.snap?.role === 'platform') {
    await triggerAutoQuotaRefresh(true);
  }
  await refreshState(false);
  setBusy(btn, false);
});

$('#btn-mobile-menu').addEventListener('click', () => {
  $('#sidebar').classList.toggle('is-open');
});

$('#sidebar-nav').addEventListener('click', (e) => {
  const btn = e.target.closest('[data-tab]');
  if (!btn) return;
  const prevTab = state.tab;
  state.tab = btn.dataset.tab;
  $('#sidebar').classList.remove('is-open');
  renderAll();
  if (state.tab === 'accounts' && prevTab !== 'accounts') {
    triggerAutoQuotaRefresh(false);
  }
});

$('#btn-primary-cta').addEventListener('click', () => {
  const isPlatform = state.snap && state.snap.role === 'platform';
  if (state.tab === 'tenants' && isPlatform) {
    openTenantModal();
  } else if (state.tab === 'grants') {
    openGrantModal();
  } else if (isPlatform) {
    openOnboardingModal();
  } else {
    openGrantModal();
  }
});

// --- Render Coordinator ---

function renderAll() {
  const snap = state.snap;
  if (!snap) return;
  const isPlatform = snap.role === 'platform';
  $('#sidebar-role').textContent = isPlatform
    ? (snap.tenantName ? `管理员 · ${snap.tenantName}` : '平台管理员')
    : `租户 · ${snap.tenants[0]?.name || snap.tenantId}`;

  for (const btn of document.querySelectorAll('[data-platform-only="true"]')) {
    btn.hidden = !isPlatform;
  }
  if (!isPlatform && (state.tab === 'accounts' || state.tab === 'tenants' || state.tab === 'swaps' || state.tab === 'errors')) {
    state.tab = 'overview';
  }
  if (!isPlatform && state.auditSubTab === 'token') {
    state.auditSubTab = 'audit';
  }

  if (isPlatform) refreshErrorSummary();
  // Nav badges
  for (const btn of document.querySelectorAll('#sidebar-nav .nav__item')) {
    btn.classList.toggle('is-active', btn.dataset.tab === state.tab);
  }
  const alertEl = $('#nav-alert-count');
  alertEl.textContent = String(snap.summary.alertAccounts || 0);
  alertEl.hidden = !(snap.summary.alertAccounts > 0);
  $('#nav-tenants-count').textContent = String(snap.tenants.length);
  $('#nav-devices-count').textContent = String(snap.devices.filter((d) => d.status === 'active').length);
  $('#nav-grants-count').textContent = String(snap.grants.length);
  const swapEl = $('#nav-swap-count');
  const pendingSwaps = snap.summary.pendingSwapRequests || 0;
  swapEl.textContent = String(pendingSwaps);
  swapEl.hidden = !(pendingSwaps > 0);

  // Topbar title & primary action
  const metaMap = {
    overview: ['总览', isPlatform ? '接入账号' : '发放授权'],
    accounts: ['账号', '接入账号'],
    tenants: ['租户与池', '新建租户'],
    devices: ['设备', ''],
    grants: ['授权', '发放授权'],
    swaps: ['换号审批', ''],
    errors: ['报错', ''],
    audit: ['日志', isPlatform ? '接入账号' : '发放授权'],
  };
  const [title, ctaLabel] = metaMap[state.tab] || metaMap.overview;
  $('#page-title').textContent = title;
  $('#page-meta').textContent = '';
  $('#page-meta').hidden = true;
  $('#btn-primary-cta').hidden = !ctaLabel;
  $('#btn-primary-cta-text').textContent = ctaLabel;

  const ws = $('#workspace');
  switch (state.tab) {
    case 'overview':
      ws.innerHTML = renderOverview(snap);
      break;
    case 'accounts':
      renderAccounts(snap);
      break;
    case 'tenants':
      ws.innerHTML = renderTenantsAndPools(snap);
      break;
    case 'devices':
      ws.innerHTML = renderDevices(snap);
      break;
    case 'grants':
      ws.innerHTML = renderGrants(snap);
      break;
    case 'swaps':
      ws.innerHTML = renderSwapRequests(snap);
      break;
    case 'errors':
      renderErrors();
      break;
    case 'audit':
      renderAudit(snap);
      break;
  }
}

// --- Overview Tab ---

function renderOverview(snap) {
  const s = snap.summary;
  const isPlatform = snap.role === 'platform';
  const alertAccounts = snap.accounts.filter((a) => a.mode === 'needs_relogin' || a.mode === 'lease_lost');

  const alertBanner = alertAccounts.length
    ? `<div class="banner banner--danger">
         <div class="banner__body">
           <svg class="icon"><use href="#i-alert"></use></svg>
           <div>
             <strong>${alertAccounts.length} 个账号异常</strong>
             <div class="cell-sub">
               ${alertAccounts.map((a) => `${esc(a.label)} (${esc(accountModeMeta(a.mode).label)})`).join('、')}
             </div>
           </div>
         </div>
         ${isPlatform ? '<button type="button" class="btn btn--danger btn--sm" data-nav-alert="1">处理</button>' : ''}
       </div>`
    : '';

  const recentAudit = snap.auditLogs.slice(0, 8);
  const recentToken = snap.tokenEvents.slice(0, 8);

  return `
    ${alertBanner}
    <section class="kpi-grid">
      <div class="kpi-card">
        <div class="kpi-card__label">账号</div>
        <div class="kpi-card__value">${s.totalAccounts}</div>
        <div class="kpi-card__sub">空闲 ${s.idleAccounts} · A ${s.sharedAccounts} · B ${s.leasedAccounts}</div>
      </div>
      <div class="kpi-card">
        <div class="kpi-card__label">在线设备</div>
        <div class="kpi-card__value">${s.onlineDevices}</div>
        <div class="kpi-card__sub">有效 ${snap.devices.filter((d) => d.status === 'active').length}</div>
      </div>
      <div class="kpi-card">
        <div class="kpi-card__label">生效授权</div>
        <div class="kpi-card__value">${s.activeGrants}</div>
        <div class="kpi-card__sub">A ${snap.grants.filter((g) => g.kind === 'share').length} · B ${snap.grants.filter((g) => g.kind === 'lease').length}</div>
      </div>
      <div class="kpi-card">
        <div class="kpi-card__label">告警 / 租户</div>
        <div class="kpi-card__value">${s.alertAccounts} / ${s.totalTenants}</div>
        <div class="kpi-card__sub">${s.alertAccounts > 0 ? '需处理' : '正常'}</div>
      </div>
    </section>

    <section class="split-grid">
      <div class="panel">
        <div class="panel__head">
          <h2 class="panel__title">最近操作</h2>
          <button type="button" class="btn btn--sm" data-goto-tab="audit">全部</button>
        </div>
        ${recentAudit.length === 0
          ? `<div class="empty"><div class="empty__title">暂无记录</div></div>`
          : `<div class="table-wrap"><table>
              <thead><tr><th>操作</th><th>详情</th><th>时间</th></tr></thead>
              <tbody>
                ${recentAudit.map((l) => `<tr>
                  <td><div class="cell-main">${esc(l.action)}</div><div class="cell-sub mono">${esc(l.actor)}</div></td>
                  <td>${esc(l.detail || '—')}</td>
                  <td class="num muted">${esc(fmtRelative(l.at))}</td>
                </tr>`).join('')}
              </tbody>
            </table></div>`}
      </div>

      <div class="panel">
        <div class="panel__head">
          <h2 class="panel__title">${isPlatform ? 'Token 记录' : '生效授权'}</h2>
          <button type="button" class="btn btn--sm" data-goto-tab="${isPlatform ? 'audit' : 'grants'}">全部</button>
        </div>
        ${isPlatform
          ? (recentToken.length === 0
            ? `<div class="empty"><div class="empty__title">暂无记录</div></div>`
            : `<div class="table-wrap"><table>
                <thead><tr><th>账号 / 代际</th><th>事件</th><th>时间</th></tr></thead>
                <tbody>
                  ${recentToken.map((ev) => `<tr>
                    <td><div class="cell-main">${esc(ev.accountLabel)} <span class="mono muted">#${ev.generation}</span></div><div class="cell-sub">${esc(ev.detail)}</div></td>
                    <td><span class="badge ${ev.kind === 'error' || ev.kind === 'revoke' ? 'badge--danger' : 'badge--neutral'}">${esc(eventKindLabel(ev.kind))}</span></td>
                    <td class="num muted">${esc(fmtRelative(ev.at))}</td>
                  </tr>`).join('')}
                </tbody>
              </table></div>`)
          : (snap.grants.length === 0
            ? `<div class="empty"><div class="empty__title">暂无授权</div></div>`
            : `<div class="table-wrap"><table>
                <thead><tr><th>账号 / 设备</th><th>模式</th><th>剩余</th></tr></thead>
                <tbody>
                  ${snap.grants.slice(0, 6).map((g) => `<tr>
                    <td><div class="cell-main">${esc(g.accountLabel)}</div><div class="cell-sub">${esc(g.deviceName)}</div></td>
                    <td><span class="badge ${grantKindMeta(g.kind).cls}">${grantKindMeta(g.kind).label}</span></td>
                    <td class="num">${esc(fmtRemaining(g.endsAt))}</td>
                  </tr>`).join('')}
                </tbody>
              </table></div>`)}
      </div>
    </section>
  `;
}

// --- Accounts Tab ---

function renderAccounts(snap) {
  if (!$('#acc-table-slot')) {
    $('#workspace').innerHTML = `
      <div class="panel">
        <div class="panel__head">
          <div class="toolbar">
            <div class="segmented" id="acc-filters" role="tablist" aria-label="按账号状态筛选"></div>
            <div class="toolbar__group">
              <span class="muted" id="acc-quota-status" ${state.quotaRefreshing ? '' : 'hidden'}>${state.quotaRefreshing ? '额度刷新中…' : ''}</span>
              <input type="search" class="input input--search" id="acc-search" placeholder="搜索账号…" value="${esc(state.accountSearch)}">
            </div>
          </div>
        </div>
        <div id="acc-table-slot"></div>
      </div>
    `;
  }
  const filters = [
    ['all', `全部 (${snap.accounts.length})`],
    ['idle', `空闲 (${snap.summary.idleAccounts})`],
    ['shared', `A 共享 (${snap.summary.sharedAccounts})`],
    ['leased', `B 独占 (${snap.summary.leasedAccounts})`],
    ['alert', `告警 (${snap.summary.alertAccounts})`],
  ];

  $('#acc-filters').innerHTML = filters.map(([k, lbl]) => `
    <button type="button" class="segmented__item ${state.accountFilter === k ? 'is-active' : ''}" data-acc-filter="${k}">${esc(lbl)}</button>
  `).join('');
  renderAccountTable(snap);
}

function renderAccountTable(snap) {
  const devicesById = new Map(snap.devices.map((d) => [d.id, d]));
  const poolsById = new Map(snap.pools.map((p) => [p.id, p]));
  const q = state.accountSearch.trim().toLowerCase();

  const filtered = snap.accounts.filter((a) => {
    if (state.accountFilter === 'alert') {
      if (a.mode !== 'needs_relogin' && a.mode !== 'lease_lost') return false;
    } else if (state.accountFilter !== 'all' && a.mode !== state.accountFilter) {
      return false;
    }
    if (q) {
      const hay = `${a.label} ${a.email} ${a.planType} ${a.chatgptAccountId}`.toLowerCase();
      if (!hay.includes(q)) return false;
    }
    return true;
  });

  $('#acc-table-slot').innerHTML = filtered.length === 0
    ? `<div class="empty">
         <div class="empty__title">${snap.accounts.length === 0 ? '暂无账号' : '无匹配账号'}</div>
         ${snap.accounts.length === 0 ? '<button type="button" class="btn btn--primary" data-action="open-onboard">接入账号</button>' : ''}
       </div>`
    : `<div class="table-wrap"><table>
        <thead>
          <tr>
            <th>账号</th>
            <th>模式 / 状态</th>
            <th>AT / 代际</th>
            <th>5h / 7d 额度</th>
            <th>使用 / 池</th>
            <th class="actions-heading">操作</th>
          </tr>
        </thead>
        <tbody>
          ${filtered.map((a) => {
            const dm = dispatchModeMeta(a.dispatchMode);
            const mm = accountModeMeta(a.mode);
            const owner = fmtOwner(a.refreshOwner, devicesById);
            const poolNames = (a.poolIds || []).map((pid) => (poolsById.get(pid) ? poolsById.get(pid).name : pid));
            const canServerRefresh = a.refreshOwner === 'server' && a.hasRefreshToken && (a.mode === 'idle' || a.mode === 'shared');
            const showModeStatus = a.mode !== 'idle' || !a.dispatchMode;
            const usageText = a.dispatchMode === 'lease'
              ? (a.activeGrants > 0 ? '独占中' : '空闲')
              : (a.activeUsers === 0
                ? '0 人使用'
                : (a.activeGrants > a.activeUsers ? `${a.activeUsers} 人 · ${a.activeGrants} 台` : `${a.activeUsers} 人使用`));
            return `<tr>
              <td>
                <div class="cell-main">${esc(a.email || a.label)} ${a.planType ? `<span class="badge badge--neutral">${esc(a.planType)}</span>` : ''}</div>
                ${a.email && a.label && a.label !== a.email ? `<div class="cell-sub cell-note" title="备注">${esc(a.label)}</div>` : ''}
                ${a.proxyUrl ? `<div class="cell-sub mono">${esc(a.proxyUrl)}</div>` : ''}
                ${a.lastError ? `<div class="cell-error">${esc(a.lastError)}</div>` : ''}
              </td>
              <td>
                <div class="cell-badges">
                  <span class="badge ${dm.cls}">${esc(dm.label)}</span>
                  ${showModeStatus ? `<span class="badge ${mm.cls}">${esc(mm.label)}</span>` : '<span class="badge badge--neutral">空闲</span>'}
                </div>
                <div class="owner ${owner.cls}">${esc(owner.text)}</div>
                ${renderHealthCell(a)}
              </td>
              <td>
                <div class="cell-main mono">#${a.generation} ${a.hasRefreshToken ? '' : '<span class="badge badge--warn">仅 AT</span>'}</div>
                <div class="cell-sub num">${a.atExpiresAt ? esc(fmtRemaining(a.atExpiresAt)) : '—'}</div>
              </td>
              <td>${renderQuotaMini(a.quota, state.quotaRefreshing && !a.quota)}</td>
              <td>
                <div class="cell-main num">${usageText}</div>
                <div class="cell-sub">${poolNames.length ? esc(poolNames.join('、')) : '—'}</div>
              </td>
              <td>
                <div class="row-actions">
                  ${a.mode === 'needs_relogin' || a.mode === 'lease_lost'
                    ? `<button type="button" class="btn btn--primary btn--sm" data-acc-reauth="${esc(a.id)}">重登</button>`
                    : ''}
                  <button type="button" class="btn btn--sm" data-acc-refresh="${esc(a.id)}" ${canServerRefresh ? '' : 'disabled'}>续签</button>
                  <button type="button" class="btn btn--sm" data-acc-usage="${esc(a.id)}">测额</button>
                  <button type="button" class="btn btn--sm" data-acc-probe="${esc(a.id)}">深测</button>
                  <button type="button" class="btn btn--sm" data-acc-edit="${esc(a.id)}">编辑</button>
                  ${a.mode === 'leased'
                    ? `<button type="button" class="btn btn--ghost-danger btn--sm" data-acc-lost="${esc(a.id)}">标失联</button>`
                    : ''}
                  ${a.activeGrants === 0
                    ? `<button type="button" class="btn btn--ghost-danger btn--sm" data-acc-del="${esc(a.id)}">删除</button>`
                    : ''}
                </div>
              </td>
            </tr>`;
          }).join('')}
        </tbody>
      </table></div>`;
}

function renderHealthCell(a) {
  const hm = healthMeta(a.healthStatus);
  const level = probeLevelLabel(a.healthProbeLevel);
  const reset = a.healthStatus === 'rate_limited' && a.rateLimitResetAt ? ` · ${fmtRemaining(a.rateLimitResetAt)}` : '';
  const title = [a.healthCode, a.healthCheckedAt ? fmtDateTime(a.healthCheckedAt) : ''].filter(Boolean).join(' · ');
  return `<div class="cell-badges" ${title ? `title="${esc(title)}"` : ''}>
      <span class="badge ${hm.cls}">${esc(hm.label)}</span>${level ? `<span class="cell-sub mono">${esc(level)}${esc(reset)}</span>` : ''}
    </div>
    ${a.healthStatus && a.healthStatus !== 'healthy' && a.healthReason ? `<div class="cell-sub">${esc(a.healthReason)}</div>` : ''}`;
}

// --- Swap Requests Tab ---

function renderSwapRequests(snap) {
  const reqs = snap.swapRequests || [];
  const accounts = snap.accounts || [];
  const tenantsById = new Map((snap.tenants || []).map((t) => [t.id, t]));
  const poolsById = new Map((snap.pools || []).map((p) => [p.id, p]));
  return `
    <div class="panel">
      <div class="panel__head"><h2 class="panel__title">换号审批</h2></div>
      ${reqs.length === 0
        ? '<div class="empty"><div class="empty__title">暂无换号申请</div></div>'
        : `<div class="table-wrap"><table>
            <thead><tr><th>租户</th><th>原账号</th><th>用户原因</th><th>探测结论</th><th>状态</th><th class="actions-heading">操作</th></tr></thead>
            <tbody>
              ${reqs.map((r) => {
                const sm = swapStatusMeta(r.status);
                const hm = r.probeHealthStatus ? healthMeta(r.probeHealthStatus) : null;
                const level = probeLevelLabel(r.probeLevel);
                const tenant = tenantsById.get(r.tenantId);
                const allowedIds = new Set();
                for (const b of (tenant?.pools || [])) {
                  if (b.expired || fmtPoolExpiry(b.expiresAt).expired) continue;
                  const pool = poolsById.get(b.poolId);
                  if (pool) for (const aid of (pool.accountIds || [])) allowedIds.add(aid);
                }
                const candidates = accounts.filter((a) =>
                  a.id !== r.oldAccountId &&
                  a.id !== tenant?.currentAccountId &&
                  allowedIds.has(a.id) &&
                  a.refreshOwner === 'server' &&
                  (a.mode === 'idle' || a.mode === 'shared') &&
                  (a.dispatchMode !== 'lease' || a.mode === 'idle') &&
                  a.healthStatus !== 'banned' &&
                  a.healthStatus !== 'auth_invalid' &&
                  a.healthStatus !== 'downgraded' &&
                  a.healthStatus !== 'rate_limited'
                );
                return `<tr>
                  <td>
                    <div class="cell-main">${esc(r.tenantName || shortID(r.tenantId, 10))}</div>
                    <div class="cell-sub">${esc(swapSourceLabel(r.triggerSource))}${r.deviceName ? ` · ${esc(r.deviceName)}` : ''} · ${esc(fmtRelative(r.createdAt))}</div>
                  </td>
                  <td>
                    <div class="cell-main">${esc(r.oldAccountLabel || '—')}</div>
                    ${r.newAccountLabel ? `<div class="cell-sub">→ ${esc(r.newAccountLabel)}</div>` : ''}
                  </td>
                  <td>${r.reason ? esc(r.reason) : '<span class="muted">—</span>'}</td>
                  <td>
                    ${hm ? `<div class="cell-badges"><span class="badge ${hm.cls}">${esc(hm.label)}</span>${level ? `<span class="cell-sub mono">${esc(level)}</span>` : ''}</div>` : '<span class="muted">—</span>'}
                    ${r.probeHealthCode ? `<div class="cell-sub mono">${esc(r.probeHealthCode)}</div>` : ''}
                  </td>
                  <td>
                    <span class="badge ${sm.cls}">${esc(sm.label)}</span>
                    ${r.resolutionNote ? `<div class="cell-sub">${esc(r.resolutionNote)}</div>` : ''}
                  </td>
                  <td>
                    ${r.status === 'pending' ? `<div class="row-actions">
                      <select class="select select--sm" data-swap-target="${esc(r.id)}">
                        <option value="">自动选择</option>
                        ${candidates.map((a) => `<option value="${esc(a.id)}">${esc(a.label)} · ${esc(healthMeta(a.healthStatus).label)}</option>`).join('')}
                      </select>
                      <button type="button" class="btn btn--primary btn--sm" data-swap-approve="${esc(r.id)}">批准换号</button>
                      <button type="button" class="btn btn--ghost-danger btn--sm" data-swap-reject="${esc(r.id)}">驳回</button>
                    </div>` : ''}
                  </td>
                </tr>`;
              }).join('')}
            </tbody>
          </table></div>`}
    </div>
  `;
}

// --- Tenants & Pools Tab ---

function renderTenantsAndPools(snap) {
  const poolsById = new Map(snap.pools.map((p) => [p.id, p]));
  const accsById = new Map(snap.accounts.map((a) => [a.id, a]));

  return `
    <div class="panel">
      <div class="panel__head">
        <h2 class="panel__title">租户</h2>
        <button type="button" class="btn btn--primary btn--sm" data-action="new-tenant">
          <svg class="icon"><use href="#i-plus"></use></svg><span>新建租户</span>
        </button>
      </div>
      ${snap.tenants.length === 0
        ? `<div class="empty"><div class="empty__title">暂无租户</div><button type="button" class="btn btn--primary" data-action="new-tenant">新建租户</button></div>`
        : `<div class="table-wrap"><table>
            <thead><tr><th>租户</th><th>状态</th><th>设备 / 授权</th><th>模式 / 号池</th><th class="actions-heading">操作</th></tr></thead>
            <tbody>
              ${snap.tenants.map((t) => {
                const bindings = t.pools || [];
                return `<tr>
                  <td>
                    <div class="cell-main">${esc(t.name)}${t.isAdmin ? ' <span class="badge badge--brand">管理员</span>' : ''}</div>
                    <div class="cell-sub">${t.username ? `<span class="mono">${esc(t.username)}</span> · ` : ''}${esc(t.planName)}</div>
                  </td>
                  <td>
                    <span class="badge ${t.status === 'active' ? 'badge--success' : 'badge--danger'}">${t.status === 'active' ? '正常' : '暂停'}</span>
                  </td>
                  <td class="num">
                    <div>设备 ${t.activeDevices}/${t.maxDevices}</div>
                    <div class="cell-sub">A 共享 ${t.activeShared} · B 独占 ${t.activeLeases}</div>
                  </td>
                  <td>
                    <div class="cell-main">${esc(accessModeLabel(t.accessMode))}${t.accessMode === 'pool_managed' && t.currentAccountLabel ? ` <span class="cell-sub">· 当前 ${esc(t.currentAccountLabel)}</span>` : ''}</div>
                    ${t.accessMode === 'single'
                      ? `<div class="cell-sub">${esc(t.singleAccountLabel || '—')}</div>`
                      : (bindings.length
                        ? `<ul class="pool-binding-list">${bindings.map((b) => {
                          const expired = b.expired || fmtPoolExpiry(b.expiresAt).expired;
                          const name = b.poolName || (poolsById.get(b.poolId)?.name ?? shortID(b.poolId, 10));
                          return `<li class="pool-binding ${expired ? 'is-expired' : ''}"><span class="pool-binding__name">${esc(name)}</span><span class="pool-binding__exp">${esc(expired ? '已过期' : b.expiresAt ? `至 ${fmtDate(b.expiresAt)}` : '永久')}</span></li>`;
                        }).join('')}</ul>`
                        : '<span class="muted">—</span>')}
                  </td>
                  <td>
                    <div class="row-actions">
                      <button type="button" class="btn btn--sm" data-tenant-edit="${esc(t.id)}">编辑</button>
                    </div>
                  </td>
                </tr>`;
              }).join('')}
            </tbody>
          </table></div>`}
    </div>

    <div class="panel">
      <div class="panel__head">
        <h2 class="panel__title">账号池</h2>
        <button type="button" class="btn btn--sm" data-action="new-pool">
          <svg class="icon"><use href="#i-plus"></use></svg><span>新建账号池</span>
        </button>
      </div>
      ${snap.pools.length === 0
        ? `<div class="empty"><div class="empty__title">暂无账号池</div><button type="button" class="btn" data-action="new-pool">新建账号池</button></div>`
        : `<div class="table-wrap"><table>
            <thead><tr><th>名称</th><th>账号</th><th class="actions-heading">操作</th></tr></thead>
            <tbody>
              ${snap.pools.map((p) => {
                const names = (p.accountIds || []).map((aid) => (accsById.get(aid) ? accsById.get(aid).label : shortID(aid, 10)));
                return `<tr>
                  <td>
                    <div class="cell-main">${esc(p.name)}</div>
                    ${p.description ? `<div class="cell-sub">${esc(p.description)}</div>` : ''}
                    ${p.showActiveUsers ? '<div class="cell-sub">展示使用人数</div>' : ''}
                  </td>
                  <td>
                    <div class="cell-main num">${names.length} 个</div>
                    <div class="cell-sub">${names.length ? esc(names.slice(0, 6).join('、')) + (names.length > 6 ? '…' : '') : '—'}</div>
                  </td>
                  <td>
                    <div class="row-actions">
                      <button type="button" class="btn btn--sm" data-pool-edit="${esc(p.id)}">编辑</button>
                      <button type="button" class="btn btn--ghost-danger btn--sm" data-pool-del="${esc(p.id)}">删除</button>
                    </div>
                  </td>
                </tr>`;
              }).join('')}
            </tbody>
          </table></div>`}
    </div>
  `;
}

// --- Devices Tab ---

function renderDevices(snap) {
  const grantsByDev = new Map();
  for (const g of snap.grants) {
    if (!grantsByDev.has(g.deviceId)) grantsByDev.set(g.deviceId, []);
    grantsByDev.get(g.deviceId).push(g);
  }

  return `
    <div class="panel">
      <div class="panel__head">
        <h2 class="panel__title">设备</h2>
      </div>
      ${snap.devices.length === 0
        ? `<div class="empty"><div class="empty__title">暂无设备</div><div class="empty__desc">在客户端使用账号密码登录。</div></div>`
        : `<div class="table-wrap"><table>
            <thead><tr><th>设备</th><th>状态</th><th>环境</th><th>当前授权</th><th class="actions-heading">操作</th></tr></thead>
            <tbody>
              ${snap.devices.map((d) => {
                const devGrants = grantsByDev.get(d.id) || [];
                const activeG = devGrants.find((x) => x.status !== 'standby') || null;
                const standbyCount = devGrants.filter((x) => x.status === 'standby').length;
                const ai = d.appInfo || {};
                const appParts = [];
                if (ai.desktopAppName) appParts.push(`${ai.desktopAppName} ${ai.desktopAppVersion || ''}`.trim());
                if (ai.codexCliVersion) appParts.push(`CLI ${ai.codexCliVersion}`);
                const dotCls = d.status === 'revoked' ? 'dot--revoked' : d.online ? 'dot--online' : 'dot--offline';
                const stText = deviceStatusText(d);
                return `<tr>
                  <td>
                    <div class="cell-main">${esc(d.name)}</div>
                    <div class="cell-sub">${esc(d.tenantName)} · ${esc(d.os || '?')}/${esc(d.arch || '?')}</div>
                  </td>
                  <td>
                    <div class="cell-status">
                      <span class="dot ${dotCls}"></span>
                      <span>${esc(stText)}</span>
                    </div>
                  </td>
                  <td>
                    <div class="cell-main">${appParts.length ? esc(appParts.join(' · ')) : '<span class="muted">—</span>'}</div>
                  </td>
                  <td>
                    ${activeG
                      ? `<div><span class="badge ${grantKindMeta(activeG.kind).cls}">${grantKindMeta(activeG.kind).label}</span></div><div class="cell-sub">${esc(activeG.accountLabel)}${standbyCount > 0 ? ` · +${standbyCount}` : ''}</div>`
                      : standbyCount > 0
                        ? `<span class="muted">待命 ${standbyCount} 个</span>`
                        : '<span class="muted">—</span>'}
                  </td>
                  <td>
                    <div class="row-actions">
                      ${d.status === 'active'
                        ? `<button type="button" class="btn btn--ghost-danger btn--sm" data-dev-revoke="${esc(d.id)}">吊销</button>`
                        : '<span class="muted">已失效</span>'}
                    </div>
                  </td>
                </tr>`;
              }).join('')}
            </tbody>
          </table></div>`}
    </div>
  `;
}

// --- Grants Tab ---

function renderGrants(snap) {
  const devicesById = new Map(snap.devices.map((d) => [d.id, d]));
  const accsById = new Map(snap.accounts.map((a) => [a.id, a]));

  return `
    <div class="panel">
      <div class="panel__head">
        <h2 class="panel__title">授权</h2>
        <button type="button" class="btn btn--primary btn--sm" data-action="open-grant">
          <svg class="icon"><use href="#i-plus"></use></svg><span>发放授权</span>
        </button>
      </div>
      ${snap.grants.length === 0
        ? `<div class="empty"><div class="empty__title">暂无授权</div><button type="button" class="btn btn--primary" data-action="open-grant">发放授权</button></div>`
        : `<div class="table-wrap"><table>
            <thead><tr><th>账号</th><th>设备</th><th>模式 / 状态</th><th>同步</th><th>剩余</th><th class="actions-heading">操作</th></tr></thead>
            <tbody>
              ${snap.grants.map((g) => {
                const km = grantKindMeta(g.kind);
                const sm = grantStatusMeta(g.status);
                const acc = accsById.get(g.accountId);
                const targetGen = acc ? acc.generation : 0;
                const synced = targetGen > 0 && g.lastAckGeneration >= targetGen;
                return `<tr>
                  <td>
                    <div class="cell-main">${esc(g.accountLabel)}</div>
                    <div class="cell-sub">${esc(g.tenantName)}</div>
                  </td>
                  <td>
                    <div class="cell-main cell-status">
                      <span class="dot ${g.deviceOnline ? 'dot--online' : 'dot--offline'}"></span>
                      <span>${esc(g.deviceName)}</span>
                    </div>
                  </td>
                  <td>
                    <div class="cell-badges">
                      <span class="badge ${km.cls}">${km.label}</span>
                      <span class="badge ${sm.cls}">${esc(sm.label)}</span>
                    </div>
                  </td>
                  <td class="mono">
                    <div>#${g.lastAckGeneration} / #${targetGen || '?'}</div>
                    <div class="cell-sub">${g.status === 'standby' ? '待命' : synced ? '已同步' : '同步中'}</div>
                  </td>
                  <td class="num">
                    <div>${esc(fmtRemaining(g.endsAt))}</div>
                    <div class="cell-sub">${esc(fmtDateTime(g.endsAt))}</div>
                  </td>
                  <td>
                    <div class="row-actions">
                      ${g.kind === 'share'
                        ? `<button type="button" class="btn btn--sm" data-grant-rotate="${esc(g.id)}">换号</button>
                           <button type="button" class="btn btn--ghost-danger btn--sm" data-grant-release="${esc(g.id)}" data-grant-kind="share">收回</button>`
                        : `<button type="button" class="btn btn--sm" data-grant-release="${esc(g.id)}" data-grant-kind="lease" data-grant-hosting="${(devicesById.get(g.deviceId)?.hosting ?? g.deviceOnline) ? '1' : '0'}">${g.status === 'returning' ? '催还 / 强收' : '归还'}</button>`}
                    </div>
                  </td>
                </tr>`;
              }).join('')}
            </tbody>
          </table></div>`}
    </div>
  `;
}

// --- Audit & Token Events Tab ---

function renderAudit(snap) {
  if (!$('#audit-table-slot')) {
    $('#workspace').innerHTML = `
      <div class="panel">
        <div class="panel__head">
          <div class="toolbar">
            <div class="segmented" id="audit-filters"></div>
            <input type="search" class="input input--search" id="audit-search" placeholder="搜索日志…" value="${esc(state.auditSearch)}">
          </div>
        </div>
        <div id="audit-table-slot"></div>
      </div>
    `;
  }
  $('#audit-filters').innerHTML = `
    ${snap.role === 'platform' ? `<button type="button" class="segmented__item ${state.auditSubTab === 'token' ? 'is-active' : ''}" data-audit-sub="token">Token (${snap.tokenEvents.length})</button>` : ''}
    <button type="button" class="segmented__item ${state.auditSubTab === 'audit' ? 'is-active' : ''}" data-audit-sub="audit">审计 (${snap.auditLogs.length})</button>
  `;
  renderAuditTable(snap);
}

function renderAuditTable(snap) {
  const isPlatform = snap.role === 'platform';
  const q = state.auditSearch.trim().toLowerCase();

  let bodyHTML = '';
  if (state.auditSubTab === 'token' && isPlatform) {
    const items = snap.tokenEvents.filter((ev) => {
      if (!q) return true;
      return `${ev.accountLabel} ${ev.kind} ${ev.source} ${ev.detail}`.toLowerCase().includes(q);
    });
    bodyHTML = items.length === 0
      ? `<div class="empty"><div class="empty__title">暂无记录</div></div>`
      : `<div class="table-wrap"><table>
          <thead><tr><th>时间</th><th>账号</th><th>代际</th><th>来源</th><th>事件</th><th>详情</th></tr></thead>
          <tbody>
            ${items.map((ev) => `<tr>
              <td class="num muted">${esc(fmtDateTime(ev.at))}</td>
              <td class="cell-main">${esc(ev.accountLabel)}</td>
              <td class="mono">#${ev.generation}</td>
              <td class="mono muted">${esc(ev.source)}</td>
              <td><span class="badge ${ev.kind === 'error' || ev.kind === 'revoke' ? 'badge--danger' : 'badge--neutral'}">${esc(eventKindLabel(ev.kind))}</span></td>
              <td>${esc(ev.detail)}</td>
            </tr>`).join('')}
          </tbody>
        </table></div>`;
  } else {
    const items = snap.auditLogs.filter((l) => {
      if (!q) return true;
      return `${l.actor} ${l.action} ${l.targetType} ${l.detail}`.toLowerCase().includes(q);
    });
    bodyHTML = items.length === 0
      ? `<div class="empty"><div class="empty__title">暂无记录</div></div>`
      : `<div class="table-wrap"><table>
          <thead><tr><th>时间</th><th>操作者</th><th>动作</th><th>目标</th><th>详情</th></tr></thead>
          <tbody>
            ${items.map((l) => `<tr>
              <td class="num muted">${esc(fmtDateTime(l.at))}</td>
              <td class="mono">${esc(l.actor)}</td>
              <td class="cell-main">${esc(l.action)}</td>
              <td class="mono muted">${esc(l.targetType)} ${esc(shortID(l.targetId, 10))}</td>
              <td>${esc(l.detail)}</td>
            </tr>`).join('')}
          </tbody>
        </table></div>`;
  }

  $('#audit-table-slot').innerHTML = bodyHTML;
}

// --- Modals ---

function pollDeviceFlow(flowId, box, showErr) {
  state.activeDeviceFlowId = flowId;
  state.deviceFlowController = new AbortController();
  const { signal } = state.deviceFlowController;
  let failures = 0;
  async function poll() {
    try {
      const result = await api.pollDeviceLogin(flowId, { signal });
      if (signal.aborted) return;
      failures = 0;
      if (result.status === 'completed') {
        stopDeviceFlowPoll(false);
        toast(`已接入 ${result.email || result.accountId}`, 'success');
        closeModal();
        await refreshState(true);
        triggerAutoQuotaRefresh(false);
        return;
      }
      if (result.status === 'failed' || result.status === 'cancelled') {
        stopDeviceFlowPoll(false);
        box.replaceChildren();
        showErr(result.error || '设备码登录已终止');
        return;
      }
    } catch (err) {
      if (signal.aborted) return;
      if (++failures >= 3) {
        stopDeviceFlowPoll();
        box.replaceChildren();
        showErr(`连续 3 次检查设备码失败，请重新获取设备码。${err.message}`);
        return;
      }
    }
    state.deviceFlowTimer = setTimeout(poll, 3000);
  }
  state.deviceFlowTimer = setTimeout(poll, 3000);
}

function openOnboardingModal(reauthAccount = null) {
  let method = 'device'; // device | pkce | import
  let dispatchMode = reauthAccount?.dispatchMode === 'lease' ? 'lease' : 'share';
  const isReauth = Boolean(reauthAccount);
  const defaultLabel = reauthAccount ? reauthAccount.label : '';
  const defaultProxy = reauthAccount ? reauthAccount.proxyUrl : '';

  openModal(
    isReauth ? `重新登录 · ${reauthAccount.label}` : '接入账号',
    `
      <div class="form-stack">
        ${isReauth ? `<div class="banner banner--info"><div class="banner__body">重登后将恢复为空闲状态并作废旧凭据。</div></div>` : ''}
        <div class="segmented" id="onboard-tabs">
          <button type="button" class="segmented__item is-active" data-m="device">设备码</button>
          <button type="button" class="segmented__item" data-m="pkce">回调 URL</button>
          <button type="button" class="segmented__item" data-m="import">导入 JSON</button>
        </div>

        <div class="field">
          <span class="field__label">分发模式</span>
          <div class="segmented" id="ob-dispatch">
            <button type="button" class="segmented__item ${dispatchMode === 'share' ? 'is-active' : ''}" data-dm="share">A 共享</button>
            <button type="button" class="segmented__item ${dispatchMode === 'lease' ? 'is-active' : ''}" data-dm="lease">B 独占</button>
          </div>
        </div>

        <div class="field">
          <label class="field__label" for="ob-label">备注</label>
          <input id="ob-label" class="input" value="${esc(defaultLabel)}" placeholder="留空使用邮箱">
        </div>

        <div class="field">
          <label class="field__label" for="ob-proxy">出口代理（可选）</label>
          <input id="ob-proxy" class="input mono" value="${esc(defaultProxy)}" placeholder="http://... 或 socks5://...">
        </div>

        <div id="ob-stage"></div>
        <div id="ob-err" class="form-error" role="alert" hidden></div>
      </div>
    `,
    `<button type="button" class="btn" id="ob-close">关闭</button>`
  );

  $('#ob-close').addEventListener('click', closeModal);
  $('#ob-dispatch').addEventListener('click', (e) => {
    const btn = e.target.closest('[data-dm]');
    if (!btn || btn.dataset.dm === dispatchMode) return;
    dispatchMode = btn.dataset.dm;
    for (const el of e.currentTarget.querySelectorAll('[data-dm]')) {
      el.classList.toggle('is-active', el === btn);
    }
  });
  $('#onboard-tabs').addEventListener('click', (e) => {
    const btn = e.target.closest('[data-m]');
    if (!btn || btn.dataset.m === method) return;
    stopDeviceFlowPoll();
    method = btn.dataset.m;
    for (const tab of e.currentTarget.querySelectorAll('[data-m]')) {
      tab.classList.toggle('is-active', tab === btn);
    }
    renderStage();
  });

  const stage = $('#ob-stage');
  const errEl = $('#ob-err');
  const showErr = (msg) => {
    errEl.textContent = msg;
    errEl.hidden = false;
  };
  const commonPayload = () => ({
    label: $('#ob-label').value.trim(),
    proxyUrl: $('#ob-proxy').value.trim(),
    dispatchMode,
    reauthAccountId: reauthAccount ? reauthAccount.id : '',
  });

  function renderStage() {
    errEl.hidden = true;
    if (method === 'device') {
      stage.innerHTML = `
        <div class="form-stack">
          <div><button type="button" class="btn btn--primary" id="btn-start-device">获取设备码</button></div>
          <div id="device-flow-box" hidden class="form-stack"></div>
        </div>
      `;
      $('#btn-start-device').addEventListener('click', async (ev) => {
        errEl.hidden = true;
        const btn = ev.currentTarget;
        stopDeviceFlowPoll();
        const box = $('#device-flow-box');
        box.hidden = true;
        box.replaceChildren();
        setBusy(btn, true, '获取中…');
        try {
          const res = await api.startDeviceLogin(commonPayload());
          if (!res.flowId) throw new Error('未返回登录流程 ID');
          const url = safeOAuthURL(res.verificationUrl);
          if (!btn.isConnected || !url) {
            cancelDeviceFlow(res.flowId);
            if (btn.isConnected) showErr('验证地址不受信任');
            return;
          }
          box.hidden = false;
          box.innerHTML = `
            <div class="highlight-code">
              <div>
                <div class="field__hint">设备码</div>
                <div class="highlight-code__val">${esc(res.userCode)}</div>
              </div>
              <button type="button" class="btn btn--sm" id="btn-copy-uc">复制</button>
            </div>
            <div class="toolbar">
              <a class="btn btn--primary" href="${esc(url)}" target="_blank" rel="noopener noreferrer">打开验证页</a>
              <button type="button" class="btn btn--ghost-danger btn--sm" id="btn-cancel-device">取消</button>
            </div>
            <div class="field__hint" id="device-poll-status">等待授权…</div>
          `;
          $('#btn-copy-uc').addEventListener('click', async () => {
            if (await copyText(res.userCode)) toast('已复制', 'success');
          });
          $('#btn-cancel-device').addEventListener('click', () => {
            stopDeviceFlowPoll();
            box.textContent = '已取消。';
          });
          pollDeviceFlow(res.flowId, box, showErr);
        } catch (err) {
          if (btn.isConnected) showErr(err.message);
        } finally {
          setBusy(btn, false);
        }
      });
    } else if (method === 'pkce') {
      stage.innerHTML = `
        <div class="form-stack">
          <div><button type="button" class="btn btn--primary" id="btn-start-pkce">生成授权链接</button></div>
          <div id="pkce-box" hidden class="form-stack"></div>
        </div>
      `;
      $('#btn-start-pkce').addEventListener('click', async (ev) => {
        errEl.hidden = true;
        const btn = ev.currentTarget;
        const box = $('#pkce-box');
        box.hidden = true;
        box.replaceChildren();
        setBusy(btn, true, '生成中…');
        try {
          const res = await api.startPKCE(commonPayload());
          if (!btn.isConnected) return;
          const url = safeOAuthURL(res.authorizeUrl);
          if (!url) {
            showErr('授权地址不受信任');
            return;
          }
          box.hidden = false;
          box.innerHTML = `
            <div class="toolbar">
              <a class="btn btn--primary btn--sm" href="${esc(url)}" target="_blank" rel="noopener noreferrer">打开授权页</a>
              <button type="button" class="btn btn--sm" id="btn-copy-auth-url">复制链接</button>
            </div>
            <div class="field">
              <label class="field__label" for="pkce-callback">回调地址</label>
              <input id="pkce-callback" class="input mono" placeholder="http://localhost:1455/auth/callback?code=...&state=...">
            </div>
            <div><button type="button" class="btn btn--primary" id="btn-complete-pkce">提交</button></div>
          `;
          $('#btn-copy-auth-url').addEventListener('click', async () => {
            if (await copyText(url)) toast('已复制', 'success');
          });
          $('#btn-complete-pkce').addEventListener('click', async (cev) => {
            errEl.hidden = true;
            const cb = $('#pkce-callback').value.trim();
            if (!cb) {
              showErr('请粘贴完整回调地址');
              return;
            }
            const cbtn = cev.currentTarget;
            setBusy(cbtn, true, '提交中…');
            try {
              const done = await api.completePKCE({ flowId: res.flowId, callbackUrl: cb });
              if (!cbtn.isConnected) return;
              toast(`已接入 ${done.email || done.accountId}`, 'success');
              closeModal();
              await refreshState(true);
              triggerAutoQuotaRefresh(false);
            } catch (err) {
              if (cbtn.isConnected) showErr(err.message);
            } finally {
              setBusy(cbtn, false);
            }
          });
        } catch (err) {
          if (btn.isConnected) showErr(err.message);
        } finally {
          setBusy(btn, false);
        }
      });
    } else {
      stage.innerHTML = `
        <div class="form-stack">
          <div class="field">
            <div class="toolbar">
              <label class="field__label" for="imp-payload">凭据 JSON</label>
              <label class="btn btn--sm">
                选择文件
                <input type="file" id="imp-file" accept=".json,application/json" hidden>
              </label>
            </div>
            <textarea id="imp-payload" class="textarea" placeholder='{"auth_mode":"chatgpt","tokens":{"access_token":"...","refresh_token":"...","id_token":"..."}}'></textarea>
          </div>
          <label class="checkbox-row">
            <input type="checkbox" id="imp-force" checked>
            <span>导入后立即刷新（使旧端失效）</span>
          </label>
          <div><button type="button" class="btn btn--primary" id="btn-submit-import">导入</button></div>
        </div>
      `;
      $('#imp-file').addEventListener('change', async (fev) => {
        const file = fev.target.files && fev.target.files[0];
        if (!file) return;
        $('#imp-payload').value = await file.text();
      });
      $('#btn-submit-import').addEventListener('click', async (iev) => {
        errEl.hidden = true;
        const payload = $('#imp-payload').value.trim();
        if (!payload) {
          showErr('请输入有效 JSON');
          return;
        }
        const btn = iev.currentTarget;
        setBusy(btn, true, '导入中…');
        try {
          const res = await api.importAccounts({
            ...commonPayload(),
            forceRefresh: $('#imp-force').checked,
            payload,
          });
          if (!btn.isConnected) return;
          toast(`已导入 ${(res.imported && res.imported.length) || 1} 个账号`, 'success');
          closeModal();
          await refreshState(true);
          triggerAutoQuotaRefresh(false);
        } catch (err) {
          if (btn.isConnected) showErr(err.message);
        } finally {
          setBusy(btn, false);
        }
      });
    }
  }

  renderStage();
}

function openEditAccountModal(acc) {
  const pools = state.snap.pools || [];
  const selected = new Set(acc.poolIds || []);
  // Only highlight a stored mode; an unclassified account must not look like A.
  let dispatchMode = acc.dispatchMode === 'lease' || acc.dispatchMode === 'share' ? acc.dispatchMode : '';
  const modeLocked = acc.activeGrants > 0;
  openModal(
    `编辑 · ${acc.label}`,
    `
      <form id="edit-acc-form" class="form-stack">
        <div class="field">
          <span class="field__label">分发模式</span>
          <div class="segmented" id="ea-dispatch">
            <button type="button" class="segmented__item ${dispatchMode === 'share' ? 'is-active' : ''}" data-dm="share" ${modeLocked ? 'disabled' : ''}>A 共享</button>
            <button type="button" class="segmented__item ${dispatchMode === 'lease' ? 'is-active' : ''}" data-dm="lease" ${modeLocked ? 'disabled' : ''}>B 独占</button>
          </div>
          ${modeLocked ? '<span class="field__hint">收回当前授权后可切换模式</span>' : ''}
        </div>
        <div class="field">
          <label class="field__label" for="ea-label">备注</label>
          <input id="ea-label" class="input" required value="${esc(acc.label)}">
        </div>
        <div class="field">
          <label class="field__label" for="ea-proxy">出口代理（可选）</label>
          <input id="ea-proxy" class="input mono" value="${esc(acc.proxyUrl || '')}" placeholder="留空直连">
        </div>
        <div class="field">
          <span class="field__label">账号池</span>
          ${pools.length === 0
            ? '<span class="field__hint">暂无账号池</span>'
            : `<div class="check-list">
                ${pools.map((p) => `<label class="checkbox-row"><input type="checkbox" name="poolIds" value="${esc(p.id)}" ${selected.has(p.id) ? 'checked' : ''}><span>${esc(p.name)}</span></label>`).join('')}
              </div>`}
        </div>
        <div id="ea-err" class="form-error" hidden></div>
      </form>
    `,
    `<button type="button" class="btn" id="ea-cancel">取消</button>
     <button type="submit" form="edit-acc-form" class="btn btn--primary" id="ea-save">保存</button>`
  );
  $('#ea-cancel').addEventListener('click', closeModal);
  if (!modeLocked) {
    $('#ea-dispatch').addEventListener('click', (e) => {
      const btn = e.target.closest('[data-dm]');
      if (!btn || btn.dataset.dm === dispatchMode) return;
      dispatchMode = btn.dataset.dm;
      for (const el of e.currentTarget.querySelectorAll('[data-dm]')) {
        el.classList.toggle('is-active', el === btn);
      }
    });
  }
  $('#edit-acc-form').addEventListener('submit', async (e) => {
    e.preventDefault();
    const errEl = $('#ea-err');
    errEl.hidden = true;
    const btn = $('#ea-save');
    const poolIds = [...document.querySelectorAll('#edit-acc-form input[name="poolIds"]:checked')].map((el) => el.value);
    setBusy(btn, true, '保存中…');
    try {
      await api.updateAccount(acc.id, {
        label: $('#ea-label').value.trim(),
        proxyUrl: $('#ea-proxy').value.trim(),
        // '' keeps the stored mode server-side; never switch while grants are open.
        dispatchMode: modeLocked ? (acc.dispatchMode || '') : dispatchMode,
        poolIds,
      });
      toast('已保存', 'success');
      if (btn.isConnected) closeModal();
      await refreshState(true);
    } catch (err) {
      errEl.textContent = err.message;
      errEl.hidden = false;
    } finally {
      setBusy(btn, false);
    }
  });
}

const SWAP_TRIGGERS = [
  ['banned', '封禁/停用'],
  ['auth_invalid', '凭据失效'],
  ['downgraded', '会员降级'],
  ['rate_limited', '限流耗尽'],
];

function openTenantModal(existing = null) {
  const pools = state.snap.pools || [];
  const accounts = state.snap.accounts || [];
  let mode = existing?.accessMode || 'pool_free';
  const triggers = new Set(existing ? (existing.swapAutoTriggers || []) : ['banned', 'auth_invalid', 'downgraded']);
  const swapPolicy = existing?.swapPolicy === 'auto' ? 'auto' : 'manual';
  // Every current binding, including expired ones, keyed by pool id.
  const bound = new Map(((existing && existing.pools) || []).map((b) => [b.poolId, b]));
  const poolRow = (p) => {
    const b = bound.get(p.id);
    const expired = Boolean(b && (b.expired || fmtPoolExpiry(b.expiresAt).expired));
    return `<div class="pool-expiry-row ${b ? 'is-checked' : ''}" data-pool-row="${esc(p.id)}">
      <label class="checkbox-row pool-expiry-row__name">
        <input type="checkbox" name="poolIds" value="${esc(p.id)}" ${b ? 'checked' : ''}>
        <span>${esc(p.name)}</span>
        ${expired ? '<span class="badge badge--danger">已过期</span>' : ''}
      </label>
      <input type="date" class="input pool-expiry-row__date" data-pool-exp="${esc(p.id)}" aria-label="${esc(p.name)} 到期日（留空永久）"
        value="${esc(b ? fmtDate(b.expiresAt) : '')}" ${b ? '' : 'disabled'}>
    </div>`;
  };
  openModal(
    existing ? `编辑 · ${existing.name}` : '新建租户',
    `
      <form id="tenant-form" class="form-stack">
        <div class="form-grid">
          <div class="field">
            <label class="field__label" for="tf-name">名称</label>
            <input id="tf-name" class="input" required value="${esc(existing ? existing.name : '')}" placeholder="租户名称">
          </div>
          <div class="field">
            <label class="field__label" for="tf-plan">套餐</label>
            <input id="tf-plan" class="input" value="${esc(existing ? existing.planName : 'Team Pro')}">
          </div>
        </div>
        <div class="form-grid">
          <div class="field">
            <label class="field__label" for="tf-user">登录账号</label>
            <input id="tf-user" class="input" ${!existing || existing.username ? 'required' : ''} autocomplete="off" spellcheck="false" value="${esc(existing ? (existing.username || '') : '')}" placeholder="客户端与门户共用">
          </div>
          <div class="field">
            <label class="field__label" for="tf-pass">${existing && existing.hasPassword ? '重置密码' : '密码（≥6 位）'}</label>
            <input id="tf-pass" class="input" type="password" ${existing ? '' : 'required minlength="6"'} autocomplete="new-password" placeholder="${existing && existing.hasPassword ? '留空不修改' : '输入密码'}">
          </div>
        </div>
        <div class="form-grid">
          <div class="field">
            <label class="field__label" for="tf-dev">设备上限</label>
            <input id="tf-dev" class="input num" type="number" min="1" value="${existing ? existing.maxDevices : 10}">
          </div>
          ${existing ? `
          <div class="field">
            <label class="field__label" for="tf-status">状态</label>
            <select id="tf-status" class="select">
              <option value="active" ${existing.status === 'active' ? 'selected' : ''}>正常</option>
              <option value="suspended" ${existing.status === 'suspended' ? 'selected' : ''}>暂停</option>
            </select>
          </div>` : ''}
        </div>
        <div class="field">
          <label class="checkbox-row">
            <input type="checkbox" id="tf-admin" ${existing?.isAdmin ? 'checked' : ''}>
            <span>同时具备平台管理员权限</span>
          </label>
          <span class="field__hint">网页登录后进入管理控制台；桌面客户端始终按普通用户授权。</span>
        </div>
        <div class="field">
          <span class="field__label">使用模式</span>
          <div class="segmented" id="tf-mode">
            ${[['single', '固定单账号'], ['pool_free', '自选号池'], ['pool_managed', '托管号池']].map(([k, lbl]) =>
              `<button type="button" class="segmented__item ${mode === k ? 'is-active' : ''}" data-mode="${k}">${lbl}</button>`).join('')}
          </div>
        </div>
        <div class="field" data-mode-show="single">
          <label class="field__label" for="tf-single">账号</label>
          <select id="tf-single" class="select">
            <option value="">选择账号</option>
            ${accounts.map((a) => `<option value="${esc(a.id)}" ${existing?.singleAccountId === a.id ? 'selected' : ''}>${esc(a.label)} · ${esc(a.dispatchMode ? dispatchModeMeta(a.dispatchMode).label : (a.planType || a.mode))}</option>`).join('')}
          </select>
        </div>
        <div class="field" data-mode-show="pool_free pool_managed">
          <span class="field__label">账号池与有效期</span>
          ${pools.length === 0
            ? '<span class="field__hint">暂无账号池</span>'
            : `<div class="pool-expiry-list">${pools.map(poolRow).join('')}</div>
               <span class="field__hint">用户账号长期有效；每个号池单独设置到期日，留空为永久。修改已过期号池的日期即可续期。</span>`}
        </div>
        <div class="form-stack" data-mode-show="pool_managed">
          <div class="field">
            <label class="field__label" for="tf-policy">换号策略</label>
            <select id="tf-policy" class="select">
              <option value="manual" ${swapPolicy === 'manual' ? 'selected' : ''}>管理员审批</option>
              <option value="auto" ${swapPolicy === 'auto' ? 'selected' : ''}>异常自动换号</option>
            </select>
          </div>
          <div class="field">
            <span class="field__label">自动换号触发</span>
            <div class="check-list">
              ${SWAP_TRIGGERS.map(([k, lbl]) => `<label class="checkbox-row"><input type="checkbox" name="swapTriggers" value="${k}" ${triggers.has(k) ? 'checked' : ''}><span>${lbl}</span></label>`).join('')}
            </div>
          </div>
          <label class="checkbox-row"><input type="checkbox" id="tf-silent" ${existing?.swapSilentAuto ? 'checked' : ''}><span>后台检出异常时静默自动换号</span></label>
          <div class="field">
            <label class="field__label" for="tf-swap-limit">每日自动换号上限（0 为不限）</label>
            <input id="tf-swap-limit" class="input num" type="number" min="0" value="${existing?.swapDailyLimit ?? 3}">
          </div>
        </div>
        <div id="tf-err" class="form-error" hidden></div>
      </form>
    `,
    `<button type="button" class="btn" id="tf-cancel">取消</button>
     <button type="submit" form="tenant-form" class="btn btn--primary" id="tf-save">${existing ? '保存' : '创建'}</button>`
  );
  $('#tf-cancel').addEventListener('click', closeModal);
  $('#tenant-form').addEventListener('change', (e) => {
    const box = e.target.closest('input[name="poolIds"]');
    if (!box) return;
    const row = box.closest('[data-pool-row]');
    row.classList.toggle('is-checked', box.checked);
    row.querySelector('[data-pool-exp]').disabled = !box.checked;
  });
  const syncMode = () => {
    for (const btn of document.querySelectorAll('#tf-mode [data-mode]')) {
      btn.classList.toggle('is-active', btn.dataset.mode === mode);
    }
    for (const el of document.querySelectorAll('#tenant-form [data-mode-show]')) {
      el.hidden = !el.dataset.modeShow.split(' ').includes(mode);
    }
  };
  $('#tf-mode').addEventListener('click', (e) => {
    const btn = e.target.closest('[data-mode]');
    if (!btn) return;
    mode = btn.dataset.mode;
    syncMode();
  });
  syncMode();
  $('#tenant-form').addEventListener('submit', async (e) => {
    e.preventDefault();
    const errEl = $('#tf-err');
    errEl.hidden = true;
    const btn = $('#tf-save');
    const poolBindings = [...document.querySelectorAll('#tenant-form input[name="poolIds"]:checked')].map((el) => {
      const poolId = el.value;
      const date = document.querySelector(`#tenant-form [data-pool-exp="${CSS.escape(poolId)}"]`).value;
      const prev = bound.get(poolId);
      // Keep the exact stored instant when the date was not edited.
      if (prev && date === fmtDate(prev.expiresAt)) return { poolId, expiresAt: prev.expiresAt || '' };
      return { poolId, expiresAt: endOfLocalDayISO(date) };
    });
    const payload = {
      name: $('#tf-name').value.trim(),
      username: $('#tf-user').value.trim(),
      password: $('#tf-pass').value,
      planName: $('#tf-plan').value.trim(),
      maxDevices: Number($('#tf-dev').value) || 10,
      pools: mode === 'single' ? [] : poolBindings,
      accessMode: mode,
      singleAccountId: mode === 'single' ? $('#tf-single').value : '',
      swapPolicy: $('#tf-policy').value,
      swapAutoTriggers: [...document.querySelectorAll('#tenant-form input[name="swapTriggers"]:checked')].map((el) => el.value),
      swapSilentAuto: $('#tf-silent').checked,
      swapDailyLimit: $('#tf-swap-limit').value.trim() === '' ? 3 : Math.max(0, Number($('#tf-swap-limit').value) || 0),
      isAdmin: $('#tf-admin').checked,
    };
    if (mode === 'single' && !payload.singleAccountId) {
      errEl.textContent = '请选择账号';
      errEl.hidden = false;
      return;
    }
    if (existing) payload.status = $('#tf-status').value;
    if (!existing && (!payload.username || !payload.password)) {
      errEl.textContent = '请填写登录账号和密码';
      errEl.hidden = false;
      return;
    }

    setBusy(btn, true, '提交中…');
    try {
      if (existing) {
        await api.updateTenant(existing.id, payload);
      } else {
        await api.createTenant(payload);
      }
      toast(existing ? '已保存' : '已创建', 'success');
      if (btn.isConnected) closeModal();
      await refreshState(true);
    } catch (err) {
      if (!btn.isConnected) return;
      errEl.textContent = err.message;
      errEl.hidden = false;
    } finally {
      setBusy(btn, false);
    }
  });
}

function openPoolModal(existing = null) {
  const accounts = state.snap.accounts || [];
  const selected = new Set((existing && existing.accountIds) || []);
  openModal(
    existing ? `编辑 · ${existing.name}` : '新建账号池',
    `
      <form id="pool-form" class="form-stack">
        <div class="field">
          <label class="field__label" for="pf-name">名称</label>
          <input id="pf-name" class="input" required value="${esc(existing ? existing.name : '')}" placeholder="账号池名称">
        </div>
        <div class="field">
          <label class="field__label" for="pf-desc">备注（可选）</label>
          <input id="pf-desc" class="input" value="${esc(existing ? existing.description : '')}">
        </div>
        <label class="checkbox-row"><input type="checkbox" id="pf-show-users" ${existing && existing.showActiveUsers ? 'checked' : ''}><span>向用户门户展示并发使用人数</span></label>
        <div class="field">
          <span class="field__label">包含账号</span>
          ${accounts.length === 0
            ? '<span class="field__hint">暂无账号</span>'
            : `<div class="check-list">
                ${accounts.map((a) => `<label class="checkbox-row"><input type="checkbox" name="accountIds" value="${esc(a.id)}" ${selected.has(a.id) ? 'checked' : ''}><span>${esc(a.label)} (${esc(a.dispatchMode ? dispatchModeMeta(a.dispatchMode).label : (a.planType || a.mode))})</span></label>`).join('')}
              </div>`}
        </div>
        <div id="pf-err" class="form-error" hidden></div>
      </form>
    `,
    `<button type="button" class="btn" id="pf-cancel">取消</button>
     <button type="submit" form="pool-form" class="btn btn--primary" id="pf-save">保存</button>`
  );
  $('#pf-cancel').addEventListener('click', closeModal);
  $('#pool-form').addEventListener('submit', async (e) => {
    e.preventDefault();
    const errEl = $('#pf-err');
    errEl.hidden = true;
    const btn = $('#pf-save');
    const accountIds = [...document.querySelectorAll('#pool-form input[name="accountIds"]:checked')].map((el) => el.value);
    const payload = {
      name: $('#pf-name').value.trim(),
      description: $('#pf-desc').value.trim(),
      accountIds,
      showActiveUsers: $('#pf-show-users').checked,
    };
    setBusy(btn, true, '保存中…');
    try {
      if (existing) {
        await api.updatePool(existing.id, payload);
      } else {
        await api.createPool(payload);
      }
      toast('已保存', 'success');
      if (btn.isConnected) closeModal();
      await refreshState(true);
    } catch (err) {
      errEl.textContent = err.message;
      errEl.hidden = false;
    } finally {
      setBusy(btn, false);
    }
  });
}

function openGrantModal() {
  const snap = state.snap;
  const leasedDeviceIds = new Set(snap.grants.filter((g) => g.kind === 'lease').map((g) => g.deviceId));
  const grantCountByDev = new Map();
  for (const g of snap.grants) grantCountByDev.set(g.deviceId, (grantCountByDev.get(g.deviceId) || 0) + 1);
  let kind = 'share';
  let minutes = 1440;
  let term = '';
  const tenantsById = new Map(snap.tenants.map((t) => [t.id, t]));
  const poolsById = new Map(snap.pools.map((p) => [p.id, p]));
  // A grant may follow pool expiry only when one of the device tenant's
  // unexpired pools covers the account; returns the covering end or null.
  function poolCoverage(accountId, deviceId) {
    const dev = snap.devices.find((d) => d.id === deviceId);
    const tenant = dev && tenantsById.get(dev.tenantId);
    if (!tenant || !accountId) return null;
    let covered = false;
    let until = 0;
    for (const b of tenant.pools || []) {
      if (b.expired || !(poolsById.get(b.poolId)?.accountIds || []).includes(accountId)) continue;
      if (!b.expiresAt) return { until: '' };
      covered = true;
      until = Math.max(until, Date.parse(b.expiresAt));
    }
    return covered ? { until: new Date(until).toISOString() } : null;
  }

  function renderForm(accountId = '', deviceId = '') {
    const eligibleAccounts = snap.accounts.filter((a) => {
      if (a.refreshOwner !== 'server') return false;
      if (kind === 'share') {
        return a.dispatchMode === 'share' && (a.mode === 'idle' || a.mode === 'shared');
      }
      return a.dispatchMode === 'lease' && a.mode === 'idle' && a.hasRefreshToken;
    });
    const eligibleDevices = snap.devices.filter((d) => d.status === 'active' && (kind === 'share' || !leasedDeviceIds.has(d.id)));
    // Mirror what the <select>s will show: a stale choice renders "请重新选择".
    const pick = (list, id) => (list.some((x) => x.id === id) ? id : id ? '' : (list[0]?.id || ''));
    const selAccount = pick(eligibleAccounts, accountId);
    const selDevice = pick(eligibleDevices, deviceId);
    const coverage = poolCoverage(selAccount, selDevice);
    // Default to following the pool whenever the account is covered.
    const follow = coverage !== null && term !== 'custom';

    openModal(
      '发放授权',
      `
        <form id="grant-form" class="form-stack">
          <div class="field">
            <span class="field__label">模式</span>
            <div class="segmented" id="gr-kind">
              <button type="button" class="segmented__item ${kind === 'share' ? 'is-active' : ''}" data-k="share">A 共享</button>
              <button type="button" class="segmented__item ${kind === 'lease' ? 'is-active' : ''}" data-k="lease">B 独占</button>
            </div>
          </div>

          <div class="field">
            <label class="field__label" for="gr-acc">账号 (${eligibleAccounts.length})</label>
            <select id="gr-acc" class="select" required>
              ${accountId && eligibleAccounts.length && !eligibleAccounts.some((a) => a.id === accountId)
                ? '<option value="">请重新选择</option>' : ''}
              ${eligibleAccounts.length === 0
                ? '<option value="">无可用账号</option>'
                : eligibleAccounts.map((a) => `<option value="${esc(a.id)}" ${a.id === accountId ? 'selected' : ''}>${esc(a.label)}${kind === 'share' ? ` (${a.activeUsers} 人使用)` : ''}</option>`).join('')}
            </select>
          </div>

          <div class="field">
            <label class="field__label" for="gr-dev">设备 (${eligibleDevices.length})</label>
            <select id="gr-dev" class="select" required>
              ${deviceId && eligibleDevices.length && !eligibleDevices.some((d) => d.id === deviceId)
                ? '<option value="">请重新选择</option>' : ''}
              ${eligibleDevices.length === 0
                ? '<option value="">无可用设备</option>'
                : eligibleDevices.map((d) => {
                  const cnt = grantCountByDev.get(d.id) || 0;
                  const extra = cnt > 0 ? ` · 已有 ${cnt}` : '';
                  return `<option value="${esc(d.id)}" ${d.id === deviceId ? 'selected' : ''}>${esc(d.name)} · ${esc(d.tenantName)} (${d.online ? '在线' : '离线'}${extra})</option>`;
                }).join('')}
            </select>
          </div>

          <div class="field">
            <span class="field__label">有效期</span>
            <div class="segmented" id="gr-term">
              <button type="button" class="segmented__item ${follow ? 'is-active' : ''}" data-term="follow" ${coverage ? '' : 'disabled'}>跟随号池到期</button>
              <button type="button" class="segmented__item ${follow ? '' : 'is-active'}" data-term="custom">自定义时长</button>
            </div>
            ${follow
              ? `<span class="field__hint">${coverage.until ? `授权将于 ${esc(fmtDateTime(coverage.until))} 随号池到期，续费后自动顺延` : '号池为永久有效，授权长期有效直至收回'}</span>`
              : `${coverage ? '' : '<span class="field__hint">该账号不在设备所属租户的有效号池中，仅可指定时长（跨池特批不受号池到期影响）</span>'}
                <div class="segmented" id="gr-presets">
                  ${[[60, '1 小时'], [360, '6 小时'], [1440, '24 小时'], [10080, '7 天'], [43200, '30 天']].map(([m, lbl]) =>
                    `<button type="button" class="segmented__item ${minutes === m ? 'is-active' : ''}" data-min="${m}">${lbl}</button>`
                  ).join('')}
                </div>
                <input id="gr-minutes" class="input num" type="number" min="1" max="43200" value="${minutes}">
                ${coverage?.until ? `<span class="field__hint">超过号池到期日（${esc(fmtDateTime(coverage.until))}）的部分将自动截断</span>` : ''}`}
          </div>

          <div id="gr-err" class="form-error" hidden></div>
        </form>
      `,
      `<button type="button" class="btn" id="gr-cancel">取消</button>
       <button type="submit" form="grant-form" class="btn btn--primary" id="gr-submit" ${eligibleAccounts.length && eligibleDevices.length ? '' : 'disabled'}>确认</button>`
    );

    const readMinutes = () => {
      const el = $('#gr-minutes');
      if (el) minutes = Number(el.value) || minutes;
    };
    $('#gr-cancel').addEventListener('click', closeModal);
    $('#gr-kind').addEventListener('click', (e) => {
      const b = e.target.closest('[data-k]');
      if (!b || b.dataset.k === kind || $('#gr-submit').dataset.origText) return;
      kind = b.dataset.k;
      readMinutes();
      renderForm($('#gr-acc').value || accountId, $('#gr-dev').value);
    });
    $('#gr-term').addEventListener('click', (e) => {
      const b = e.target.closest('[data-term]');
      if (!b || b.disabled || $('#gr-submit').dataset.origText) return;
      readMinutes();
      term = b.dataset.term;
      renderForm($('#gr-acc').value, $('#gr-dev').value);
    });
    for (const sel of ['#gr-acc', '#gr-dev']) {
      $(sel).addEventListener('change', () => {
        readMinutes();
        renderForm($('#gr-acc').value, $('#gr-dev').value);
      });
    }
    $('#gr-presets')?.addEventListener('click', (e) => {
      const b = e.target.closest('[data-min]');
      if (!b) return;
      minutes = Number(b.dataset.min);
      $('#gr-minutes').value = String(minutes);
      for (const el of document.querySelectorAll('#gr-presets .segmented__item')) {
        el.classList.toggle('is-active', Number(el.dataset.min) === minutes);
      }
    });
    $('#grant-form').addEventListener('submit', async (e) => {
      e.preventDefault();
      const errEl = $('#gr-err');
      errEl.hidden = true;
      const btn = $('#gr-submit');
      setBusy(btn, true, '提交中…');
      try {
        const selAcc = $('#gr-acc').value;
        const selDev = $('#gr-dev').value;
        if (!selAcc || !selDev) {
          throw new Error('请选择账号和设备');
        }
        const followPool = follow && selAcc === selAccount && selDev === selDevice;
        const res = await api.createGrant(followPool
          ? { accountId: selAcc, deviceId: selDev, kind, followPoolExpiry: true }
          : { accountId: selAcc, deviceId: selDev, kind, minutes: Number($('#gr-minutes')?.value) || 60, followPoolExpiry: false });
        toast(res.status === 'standby' ? '已加入待命列表' : res.pushed ? '已发放并推送' : '已发放，上线后同步', 'success');
        if (btn.isConnected) closeModal();
        await refreshState(true);
      } catch (err) {
        errEl.textContent = err.message;
        errEl.hidden = false;
      } finally {
        setBusy(btn, false);
      }
    });
  }

  renderForm();
}

function openConfirmDialog({ title, message, confirmLabel, danger = true, withReason = false, lockPending = false, onConfirm }) {
  openModal(
    title,
    `
      <div class="form-stack">
        <p>${esc(message)}</p>
        ${withReason ? `<div class="field"><label class="field__label" for="cfm-reason">原因说明（可选）</label><input id="cfm-reason" class="input" placeholder="记录到审计日志"></div>` : ''}
        <div id="cfm-err" class="form-error" hidden></div>
      </div>
    `,
    `<button type="button" class="btn" id="cfm-cancel">取消</button>
     <button type="button" class="btn ${danger ? 'btn--danger' : 'btn--primary'}" id="cfm-ok">${esc(confirmLabel)}</button>`
  );
  $('#cfm-cancel').addEventListener('click', closeModal);
  $('#cfm-ok').addEventListener('click', async () => {
    const errEl = $('#cfm-err');
    errEl.hidden = true;
    const btn = $('#cfm-ok');
    const reason = withReason ? $('#cfm-reason').value.trim() : '';
    if (lockPending) {
      setModalLocked(true);
      $('#cfm-cancel').disabled = true;
    }
    setBusy(btn, true, '处理中…');
    try {
      const keepOpen = (await onConfirm(reason)) === true;
      if (!keepOpen && btn.isConnected) closeModal();
      await refreshState(true);
    } catch (err) {
      if (!btn.isConnected) return;
      if (lockPending) {
        setModalLocked(false);
        $('#cfm-cancel').disabled = false;
      }
      errEl.textContent = err.message;
      errEl.hidden = false;
    } finally {
      setBusy(btn, false);
    }
  });
}

// --- Delegated Workspace Event Listeners ---

// Polls use the last committed query. Never replace a live search input.
function applySearch(input) {
  if (input.id === 'acc-search' && input.value !== state.accountSearch) {
    state.accountSearch = input.value;
    renderAccountTable(state.snap);
  } else if (input.id === 'audit-search' && input.value !== state.auditSearch) {
    state.auditSearch = input.value;
    renderAuditTable(state.snap);
  }
}

$('#workspace').addEventListener('compositionstart', (e) => {
  e.target.dataset.composing = 'true';
});
$('#workspace').addEventListener('compositionend', (e) => {
  delete e.target.dataset.composing;
  applySearch(e.target);
});
$('#workspace').addEventListener('input', (e) => {
  if (!e.isComposing && !e.target.dataset.composing) applySearch(e.target);
});

$('#workspace').addEventListener('click', async (e) => {
  const snap = state.snap;
  if (!snap) return;

  const navAlert = e.target.closest('[data-nav-alert]');
  if (navAlert) {
    state.tab = 'accounts';
    state.accountFilter = 'alert';
    renderAll();
    triggerAutoQuotaRefresh(false);
    return;
  }

  const gotoTab = e.target.closest('[data-goto-tab]');
  if (gotoTab) {
    const prevTab = state.tab;
    state.tab = gotoTab.dataset.gotoTab;
    renderAll();
    if (state.tab === 'accounts' && prevTab !== 'accounts') triggerAutoQuotaRefresh(false);
    return;
  }

  const accFilter = e.target.closest('[data-acc-filter]');
  if (accFilter) {
    state.accountFilter = accFilter.dataset.accFilter;
    renderAccounts(snap);
    return;
  }

  const auditSub = e.target.closest('[data-audit-sub]');
  if (auditSub) {
    state.auditSubTab = auditSub.dataset.auditSub;
    renderAudit(snap);
    return;
  }

  const actionEl = e.target.closest('[data-action]');
  if (actionEl) {
    const act = actionEl.dataset.action;
    if (act === 'open-onboard') openOnboardingModal();
    else if (act === 'new-tenant') openTenantModal();
    else if (act === 'new-pool') openPoolModal();
    else if (act === 'open-grant') openGrantModal();
    return;
  }

  // Account row actions
  const reauthBtn = e.target.closest('[data-acc-reauth]');
  if (reauthBtn) {
    const acc = snap.accounts.find((a) => a.id === reauthBtn.dataset.accReauth);
    if (acc) openOnboardingModal(acc);
    return;
  }

  const refBtn = e.target.closest('[data-acc-refresh]');
  if (refBtn) {
    setBusy(refBtn, true, '续签中');
    try {
      const res = await api.refreshAccount(refBtn.dataset.accRefresh);
      toast(`续签成功，已更新至 Gen #${res.generation}`, 'success');
      await refreshState(true);
    } catch (err) {
      if (err.status === 401) return;
      toast(err.message, 'error');
      await refreshState(true);
    } finally {
      setBusy(refBtn, false);
    }
    return;
  }

  const usageBtn = e.target.closest('[data-acc-usage]');
  if (usageBtn) {
    setBusy(usageBtn, true, '探测中');
    try {
      await api.checkAccountUsage(usageBtn.dataset.accUsage);
      toast('已刷新 5h/7d 额度快照', 'success');
      await refreshState(true);
    } catch (err) {
      if (err.status === 401) return;
      toast(err.message, 'error');
    } finally {
      setBusy(usageBtn, false);
    }
    return;
  }

  const probeBtn = e.target.closest('[data-acc-probe]');
  if (probeBtn) {
    setBusy(probeBtn, true, '深测中');
    try {
      const res = await api.probeAccount(probeBtn.dataset.accProbe, true);
      const r = res.result || {};
      const hm = healthMeta(r.status);
      const level = probeLevelLabel(r.level);
      toast(`${level ? `${level} · ` : ''}${hm.label}${r.status !== 'healthy' && r.reason ? `：${r.reason}` : ''}`, r.status === 'healthy' ? 'success' : 'error');
      await refreshState(true);
    } catch (err) {
      if (err.status === 401) return;
      toast(err.message, 'error');
      await refreshState(true);
    } finally {
      setBusy(probeBtn, false);
    }
    return;
  }

  const approveBtn = e.target.closest('[data-swap-approve]');
  if (approveBtn) {
    const id = approveBtn.dataset.swapApprove;
    const sel = document.querySelector(`[data-swap-target="${CSS.escape(id)}"]`);
    setBusy(approveBtn, true, '换号中');
    try {
      const res = await api.approveSwap(id, sel ? sel.value : '');
      toast(res.message || '已换号', 'success');
    } catch (err) {
      if (err.status === 401) return;
      toast(err.message, 'error');
    } finally {
      setBusy(approveBtn, false);
      await refreshState(true);
    }
    return;
  }

  const rejectBtn = e.target.closest('[data-swap-reject]');
  if (rejectBtn) {
    const id = rejectBtn.dataset.swapReject;
    openConfirmDialog({
      title: '驳回换号申请',
      message: '驳回后用户继续使用当前账号。',
      confirmLabel: '驳回',
      withReason: true,
      onConfirm: async (reason) => {
        await api.rejectSwap(id, reason);
        toast('已驳回', 'success');
      },
    });
    return;
  }

  const editAccBtn = e.target.closest('[data-acc-edit]');
  if (editAccBtn) {
    const acc = snap.accounts.find((a) => a.id === editAccBtn.dataset.accEdit);
    if (acc) openEditAccountModal(acc);
    return;
  }

  const lostBtn = e.target.closest('[data-acc-lost]');
  if (lostBtn) {
    const acc = snap.accounts.find((a) => a.id === lostBtn.dataset.accLost);
    if (!acc) return;
    openConfirmDialog({
      title: `标记失联 · ${acc.label}`,
      message: '将中止当前租约并锁定该账号，之后需重新登录。',
      confirmLabel: '确认',
      withReason: true,
      onConfirm: async (reason) => {
        await api.markAccountLost(acc.id, reason);
        toast('已标记失联', 'success');
      },
    });
    return;
  }

  const delAccBtn = e.target.closest('[data-acc-del]');
  if (delAccBtn) {
    const acc = snap.accounts.find((a) => a.id === delAccBtn.dataset.accDel);
    if (!acc) return;
    openConfirmDialog({
      title: `删除 · ${acc.label}`,
      message: '永久删除该账号及相关记录，不可撤销。',
      confirmLabel: '删除',
      onConfirm: async () => {
        await api.deleteAccount(acc.id);
        toast('已删除', 'success');
      },
    });
    return;
  }

  // Tenant & Pool actions
  const tenEditBtn = e.target.closest('[data-tenant-edit]');
  if (tenEditBtn) {
    const t = snap.tenants.find((x) => x.id === tenEditBtn.dataset.tenantEdit);
    if (t) openTenantModal(t);
    return;
  }
  const poolEditBtn = e.target.closest('[data-pool-edit]');
  if (poolEditBtn) {
    const p = snap.pools.find((x) => x.id === poolEditBtn.dataset.poolEdit);
    if (p) openPoolModal(p);
    return;
  }
  const poolDelBtn = e.target.closest('[data-pool-del]');
  if (poolDelBtn) {
    const p = snap.pools.find((x) => x.id === poolDelBtn.dataset.poolDel);
    if (!p) return;
    openConfirmDialog({
      title: `删除 · ${p.name}`,
      message: '仅删除编组，不影响池内账号与授权。',
      confirmLabel: '删除',
      onConfirm: async () => {
        await api.deletePool(p.id);
        toast('已删除', 'success');
      },
    });
    return;
  }

  // Device revoke
  const revDevBtn = e.target.closest('[data-dev-revoke]');
  if (revDevBtn) {
    const d = snap.devices.find((x) => x.id === revDevBtn.dataset.devRevoke);
    if (!d) return;
    openConfirmDialog({
      title: `吊销 · ${d.name}`,
      message: '立即断开连接并清除该设备上的托管登录，不可恢复。',
      confirmLabel: '吊销',
      withReason: true,
      onConfirm: async (reason) => {
        await api.revokeDevice(d.id, reason);
        toast('已吊销', 'success');
      },
    });
    return;
  }

  // Grant rotate / release
  const rotGrantBtn = e.target.closest('[data-grant-rotate]');
  if (rotGrantBtn) {
    setBusy(rotGrantBtn, true, '换号中');
    try {
      const res = await api.rotateGrant(rotGrantBtn.dataset.grantRotate);
      toast(res.status === 'standby' ? '已替换待命账号' : '已换号并推送', 'success');
      await refreshState(true);
    } catch (err) {
      if (err.status === 401) return;
      toast(err.message, 'error');
    } finally {
      setBusy(rotGrantBtn, false);
    }
    return;
  }

  const relGrantBtn = e.target.closest('[data-grant-release]');
  if (relGrantBtn) {
    const gid = relGrantBtn.dataset.grantRelease;
    const gKind = relGrantBtn.dataset.grantKind;
    const hosting = relGrantBtn.dataset.grantHosting === '1';

    if (gKind === 'share') {
      openConfirmDialog({
        title: '收回授权',
        message: '将停止推送并清除该设备上的托管登录。',
        confirmLabel: '收回',
        onConfirm: async () => {
          await api.releaseGrant(gid, false);
          toast('已收回', 'success');
        },
      });
    } else {
      openModal(
        '归还租约',
        `
          <div class="form-stack">
            <p>${hosting ? '托管已连接，建议优雅归还，自动回传凭据并恢复空闲。' : '托管未连接，优雅归还将在重新连接后执行。强制收回会标记账号失联。'}</p>
            <div id="rel-err" class="form-error" hidden></div>
          </div>
        `,
        `<button type="button" class="btn" id="rel-cancel">取消</button>
         <button type="button" class="btn btn--ghost-danger" id="rel-force">强制收回</button>
         <button type="button" class="btn btn--primary" id="rel-graceful">优雅归还</button>`
      );
      $('#rel-cancel').addEventListener('click', closeModal);
      const runRelease = async (force, btn) => {
        const errEl = $('#rel-err');
        errEl.hidden = true;
        setBusy(btn, true, '处理中…');
        try {
          const res = await api.releaseGrant(gid, force);
          toast(res.status === 'returning' ? '已下发归还指令，等待设备回传确认' : '已强制收回并标记账号失联', 'success');
          if (btn.isConnected) closeModal();
          await refreshState(true);
        } catch (err) {
          errEl.textContent = err.message;
          errEl.hidden = false;
        } finally {
          setBusy(btn, false);
        }
      };
      $('#rel-graceful').addEventListener('click', (ev) => runRelease(false, ev.currentTarget));
      $('#rel-force').addEventListener('click', (ev) => runRelease(true, ev.currentTarget));
    }
  }
});


// --- Platform error inbox ---
const reportNames = { manual: '反馈', crash: '崩溃', error: '错误' };
const reportStates = { new: '新', triaged: '处理中', resolved: '已解决', ignored: '已忽略' };
const serverState = r => r.resolvedAt ? '已处理' : r.reopened ? '复发' : '未处理';
function options(labels, selected) {
  return Object.entries(labels).map(([v, label]) => `<option value="${v}" ${v === selected ? 'selected' : ''}>${label}</option>`).join('');
}
async function refreshErrorSummary() {
  try {
    const { newReports, openServerErrors } = await api.errorLogs('error-logs/summary');
    if (state.snap?.role !== 'platform') return;
    const badge = $('#nav-error-count');
    badge.textContent = newReports + openServerErrors;
    badge.hidden = !(newReports + openServerErrors);
    if ($('#report-count')) {
      $('#report-count').textContent = newReports;
      $('#server-count').textContent = openServerErrors;
    }
  } catch (err) {
    if (state.tab === 'errors') toast(err.message, 'error');
  }
}

function errorTime(t) {
  const iso = new Date(t * 1000).toISOString();
  return `<span class="num muted" title="${fmtDateTime(iso)}">${fmtRelative(iso)}</span>`;
}
function renderErrors() {
  if ($('#error-list')) { $('#error-list').refresh(); return; }
  $('#workspace').innerHTML = `<div class="panel"><div class="panel__head"><div class="toolbar">
    <div class="segmented" id="error-tabs">
      <button class="segmented__item is-active">客户端上报 (<span id="report-count">…</span>)</button>
      <button class="segmented__item">服务端错误 (<span id="server-count">…</span>)</button>
    </div>
    <input type="search" class="input input--search" id="error-search" placeholder="搜索报错…">
    <select class="input" aria-label="状态" id="error-filter"></select>
    <select class="input" aria-label="类型" id="error-kind">${options({'':'全部类型', ...reportNames})}</select>
    </div></div><div id="error-list"></div></div>`;
  const slot = $('#error-list'), search = $('#error-search'), filter = $('#error-filter'), kind = $('#error-kind');
  const tabs = [...$('#error-tabs').children];
  let client = true, sequence = 0, timer, rows = [];
  function selectTab(i) {
    tabs.forEach((b, j) => b.classList.toggle('is-active', i === j));
    client = i === 0;
    filter.innerHTML = options(client ? { '':'全部状态', ...reportStates } : { all:'全部状态', open:'未处理', resolved:'已处理' });
    kind.hidden = !client;
    rows = [];
    load();
  }
  async function load(more = false) {
    const seq = ++sequence;
    const query = new URLSearchParams({ q:search.value.trim(), limit:100 });
    if (client) {
      query.set('status', filter.value);
      query.set('kind', kind.value);
      if (more) query.set('before', rows.at(-1).createdAt + ',' + rows.at(-1).id);
    } else query.set('state', filter.value);
    const path = client ? 'client-reports' : 'server-errors';
    try {
      const page = await api.errorLogs(path + '?' + query);
      if (seq !== sequence || !slot.isConnected) return;
      rows = more ? rows.concat(page) : page;
      const columns = client ? ['编号','类型','标题','租户 / 设备','版本 / 系统','状态','时间'] : ['级别','组件','消息','次数','首次出现','最近出现','状态'];
      slot.innerHTML = rows.length ? `<div class="table-wrap"><table><thead><tr>${columns.map(c => `<th>${c}</th>`).join('')}</tr></thead><tbody>${rows.map(r => {
        const id = r.id || r.fingerprint;
        const title = r.title || r.description || r.message || '无标题';
        const type = client ? reportNames[r.kind] : r.level === 'panic' ? '崩溃' : '错误';
        const color = client ? {manual:'brand',error:'warn',crash:'danger'}[r.kind] : r.level === 'panic' ? 'danger' : 'warn';
        const badge = `<span class="badge badge--${color}">${type}</span>`;
        return `<tr tabindex="0" data-error="${esc(id)}">
          ${client ? `<td class="mono">${esc(id)}</td><td>${badge}</td>` : `<td>${badge}</td><td>${esc(r.component)}</td>`}
          <td><div class="cell-main error-title" title="${esc(title)}">${esc(title)}</div>${client && r.count > 1 ? ' ×' + r.count : ''}</td>
          ${client ? `<td>${r.verified ? esc(r.tenantId + ' / ' + r.deviceId) : '<span class="badge badge--neutral">未验证</span>'}</td>
            <td>${esc(r.appVersion)} / ${esc(r.os)}</td><td>${reportStates[r.status]}</td><td>${errorTime(r.createdAt)}</td>` :
          `<td>${r.count}</td><td>${errorTime(r.firstSeen)}</td><td>${errorTime(r.lastSeen)}</td><td>${serverState(r)}</td>`}</tr>`;
      }).join('')}</tbody></table></div>` : '<div class="empty"><div class="empty__title">暂无记录</div></div>';
      if (client && page.length === 100) {
        const moreBtn = document.createElement('button');
        moreBtn.className = 'btn';
        moreBtn.textContent = '加载更多';
        moreBtn.onclick = () => load(true);
        slot.append(moreBtn);
      }
      slot.onclick = e => {
        const id = e.target.closest('[data-error]')?.dataset.error;
        if (id) openError(path + '/' + encodeURIComponent(id), client, slot);
      };
      slot.onkeydown = e => { if (e.key === 'Enter' && e.target.dataset.error) e.target.click(); };
    } catch (err) { if (slot.isConnected) toast(err.message, 'error'); }
  }
  slot.refresh = (force = false) => { if (force || rows.length <= 100) load(); };
  tabs.forEach((b,i) => { b.onclick = () => selectTab(i); });
  search.oninput = () => { clearTimeout(timer); timer = setTimeout(() => load(), 250); };
  filter.onchange = kind.onchange = () => load();
  selectTab(0);
}

async function openError(path, client, slot) {
  try {
    const r = await api.errorLogs(path);
    if (!slot.isConnected || modal.open) return;
    const p = r.payload || {}, d = p.diagnostics || {};
    const block = (title, value, id, filter = '') => value ? `<details><summary>${title}</summary>
      ${filter} <button class="btn" data-copy="${id}">复制</button><pre id="${id}" class="mono">${esc(value)}</pre></details>` : '';
    const stack = block('崩溃栈', p.crash?.stack || r.stack, 'error-stack');
    const logs = block('客户端日志', p.logs, 'error-logs', `<select id="log-level" aria-label="日志级别">${options({'':'全部级别', ERROR:'错误', WARN:'警告', INFO:'信息'})}</select>`);
    const json = value => value && JSON.stringify(value, null, 2);
    const details = client ? `<div class="toolbar">${reportNames[r.kind]} · ${errorTime(r.createdAt)}
      <select class="input" aria-label="处理状态" id="report-status">${options(reportStates,r.status)}</select></div>
      <strong>${esc(r.title)}</strong><pre>${esc(r.description || '未填写描述')}</pre>
      <div>联系方式　${esc(r.contact || '未填写')}</div>
      <div>环境　${esc([r.appVersion,r.os,r.arch,r.tenantId || '未验证',r.deviceId,d.connection,d.lifecycle?.intent,d.authMode].filter(Boolean).join(' / '))}</div>
      ${stack}${logs}${block('界面错误',json(p.uiErrors),'error-ui')}${block('诊断信息',json(d),'error-data')}
      <label class="field">管理员备注<textarea class="input" maxlength="4000" id="report-note">${esc(r.adminNote)}</textarea></label>` :
      `<div>${serverState(r)} · 共 ${r.count} 次 · ${errorTime(r.lastSeen)}</div><pre>${esc(r.message)}</pre>${stack}${block('最近上下文', r.context, 'error-context')}`;
    openModal(client ? r.id : '服务端错误 · ' + r.component, `<div class="form-stack">${details}</div>`,
      `<button class="btn btn--danger" id="error-delete">删除</button>
       ${client ? `<a class="btn" href="/api/${path}/download" download>下载 JSON</a>` : ''}
       ${client || !r.resolvedAt ? `<button class="btn btn--primary" id="error-save">${client ? '保存' : '标记已处理'}</button>` : ''}`);
    modal.classList.add('error-detail');
    for (const b of modal.querySelectorAll('[data-copy]')) {
      b.onclick = async () => toast(await copyText($('#' + b.dataset.copy).textContent) ? '已复制' : '复制失败');
    }
    if (logs) $('#log-level').onchange = e => {
      $('#error-logs').textContent = p.logs.split('\n').filter(l => !e.target.value || l.includes(' ' + e.target.value + ' ')).join('\n');
    };
    $('#error-delete').onclick = () => openConfirmDialog({ title:'删除记录', message:'删除后无法恢复，确定继续吗？', confirmLabel:'删除',
      onConfirm: async () => { await api.errorLogs(path,'DELETE'); renderErrorsAfterAction(); } });
    const save = $('#error-save');
    if (save) save.onclick = async () => {
      setBusy(save, true, '保存中…');
      try {
        if (client) await api.errorLogs(path, 'PATCH', { status:$('#report-status').value, adminNote:$('#report-note').value });
        else await api.errorLogs(path + '/resolve','POST',{});
        if (save.isConnected) closeModal();
        renderErrorsAfterAction();
      } catch (err) { toast(err.message, 'error'); }
      finally { setBusy(save, false); }
    };
    function renderErrorsAfterAction() {
      if (!slot.isConnected) return;
      slot.refresh(true);
      refreshErrorSummary();
    }
  } catch (err) { toast(err.message, 'error'); }
}
boot();
