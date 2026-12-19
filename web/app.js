import { api, createStatePoller, setUnauthorizedHandler } from './api.js';
import {
  esc,
  fmtDateTime,
  fmtRelative,
  fmtRemaining,
  shortID,
  accountModeMeta,
  grantKindMeta,
  grantStatusMeta,
  eventKindLabel,
  fmtOwner,
  renderQuotaMini,
  renderEnrollment,
  safeOAuthURL,
  copyText,
  createToaster,
  setBusy,
} from './format.js';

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

const poller = createStatePoller({
  canPoll: () => !document.hidden && !modal.open,
  onSnapshot(snap) {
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
}

function returnToLogin() {
  poller.stop();
  resetWorkspace();
  $('#login-error').hidden = true;
  const key = $('#login-key');
  key.type = 'password';
  key.value = '';
  showView('login');
  key.focus();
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
    state.snap = await api.state();
    enterApp();
  } catch (err) {
    if (err.status === 401) return;
    $('#boot-error-msg').textContent = err.message || '无法连接到控制面服务';
    $('#boot-error').hidden = false;
  }
}

$('#btn-boot-retry').addEventListener('click', boot);

$('#btn-toggle-key').addEventListener('click', () => {
  const inp = $('#login-key');
  inp.type = inp.type === 'password' ? 'text' : 'password';
});

$('#login-form').addEventListener('submit', async (e) => {
  e.preventDefault();
  const errEl = $('#login-error');
  const submitBtn = $('#login-submit');
  const key = $('#login-key').value.trim();
  errEl.hidden = true;
  if (!key) {
    errEl.textContent = '请输入管理密钥';
    errEl.hidden = false;
    return;
  }
  setBusy(submitBtn, true, '正在验证…');
  try {
    await api.login(key);
    $('#login-key').value = '';
    state.snap = await api.state();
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
}

$('#btn-refresh').addEventListener('click', async () => {
  const btn = $('#btn-refresh');
  setBusy(btn, true);
  await refreshState(false);
  setBusy(btn, false);
});

$('#btn-mobile-menu').addEventListener('click', () => {
  $('#sidebar').classList.toggle('is-open');
});

$('#sidebar-nav').addEventListener('click', (e) => {
  const btn = e.target.closest('[data-tab]');
  if (!btn) return;
  state.tab = btn.dataset.tab;
  $('#sidebar').classList.remove('is-open');
  renderAll();
});

$('#btn-primary-cta').addEventListener('click', () => {
  const isPlatform = state.snap && state.snap.role === 'platform';
  if (state.tab === 'tenants' && isPlatform) {
    openTenantModal();
  } else if (state.tab === 'devices') {
    openEnrollCodeModal();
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
    ? '平台管理员'
    : `租户 · ${snap.tenants[0]?.name || snap.tenantId}`;

  for (const btn of document.querySelectorAll('[data-platform-only="true"]')) {
    btn.hidden = !isPlatform;
  }
  if (!isPlatform && (state.tab === 'accounts' || state.tab === 'tenants')) {
    state.tab = 'overview';
  }
  if (!isPlatform && state.auditSubTab === 'token') {
    state.auditSubTab = 'audit';
  }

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

  // Topbar title & primary action
  const metaMap = {
    overview: ['系统总览', `上次同步 ${fmtDateTime(snap.serverTime)} · Agent 端点 ${snap.agentEndpoint || '未配置'}`, isPlatform ? '接入账号' : '发放授权'],
    accounts: ['账号托管', '单刷新权持有者模型 · 支持设备码、1455 PKCE 回调与 JSON 导入', '接入账号'],
    tenants: ['租户与账号池', '多租户设备数、A/B 模式配额与账号池归属管理', '新建租户'],
    devices: ['设备管理', 'mTLS 客户端证书绑定、桌面端版本探测与远程吊销', '生成注册码'],
    grants: ['授权与租约', 'A 模式（共享 AT）与 B 模式（独占 RT 租约）同一账号严格互斥', '发放授权'],
    audit: ['审计与生命周期', '全链路 Token 代际轮换轨迹与操作审计记录', isPlatform ? '接入账号' : '发放授权'],
  };
  const [title, meta, ctaLabel] = metaMap[state.tab] || metaMap.overview;
  $('#page-title').textContent = title;
  $('#page-meta').textContent = meta;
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
             <strong>${alertAccounts.length} 个托管账号需要立即处理</strong>
             <div class="cell-sub">
               ${alertAccounts.map((a) => `${esc(a.label)} (${esc(accountModeMeta(a.mode).label)})`).join('、')}
             </div>
           </div>
         </div>
         ${isPlatform ? '<button type="button" class="btn btn--danger btn--sm" data-nav-alert="1">前往处理</button>' : ''}
       </div>`
    : '';

  const recentAudit = snap.auditLogs.slice(0, 8);
  const recentToken = snap.tokenEvents.slice(0, 8);

  return `
    ${alertBanner}
    <section class="kpi-grid">
      <div class="kpi-card">
        <div class="kpi-card__label">托管账号总数</div>
        <div class="kpi-card__value">${s.totalAccounts}</div>
        <div class="kpi-card__sub">空闲 ${s.idleAccounts} · A共享 ${s.sharedAccounts} · B独占 ${s.leasedAccounts}</div>
      </div>
      <div class="kpi-card">
        <div class="kpi-card__label">在线设备</div>
        <div class="kpi-card__value">${s.onlineDevices}</div>
        <div class="kpi-card__sub">总有效设备 ${snap.devices.filter((d) => d.status === 'active').length} 台</div>
      </div>
      <div class="kpi-card">
        <div class="kpi-card__label">生效授权与租约</div>
        <div class="kpi-card__value">${s.activeGrants}</div>
        <div class="kpi-card__sub">A 模式 ${snap.grants.filter((g) => g.kind === 'share').length} · B 模式 ${snap.grants.filter((g) => g.kind === 'lease').length}</div>
      </div>
      <div class="kpi-card">
        <div class="kpi-card__label">异常告警 / 租户数</div>
        <div class="kpi-card__value">${s.alertAccounts} / ${s.totalTenants}</div>
        <div class="kpi-card__sub">${s.alertAccounts > 0 ? '存在需重登或失联账号' : '所有账号状态健康'}</div>
      </div>
    </section>

    <section class="mode-strip">
      <div class="mode-box">
        <div class="mode-box__title"><span class="badge badge--brand">模式 A</span> 共享下发 Access Token</div>
        <p class="mode-box__desc">服务端独占 refresh_token 并提前续签，向多台在线设备推送最新 AT；客户端 auth.json 仅写入占位 RT，绝不消耗服务端真实 RT。</p>
      </div>
      <div class="mode-box">
        <div class="mode-box__title"><span class="badge badge--success">模式 B</span> 独占租约（移交刷新权）</div>
        <p class="mode-box__desc">服务端先强制刷新一代新凭据再转交单台设备，同时停止服务端刷新；Agent 监听本地轮换并按代际回传备份，归还后收回刷新权。</p>
      </div>
    </section>

    <section class="split-grid">
      <div class="panel">
        <div class="panel__head">
          <div>
            <h2 class="panel__title">最近操作审计</h2>
            <p class="panel__sub">最新 ${recentAudit.length} 条控制面与设备事件</p>
          </div>
          <button type="button" class="btn btn--sm" data-goto-tab="audit">查看全部</button>
        </div>
        ${recentAudit.length === 0
          ? `<div class="empty"><div class="empty__title">暂无审计记录</div><div class="empty__desc">接入账号、创建租户或发放授权后将自动记录。</div></div>`
          : `<div class="table-wrap"><table>
              <thead><tr><th>动作</th><th>详情</th><th>时间</th></tr></thead>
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
          <div>
            <h2 class="panel__title">${isPlatform ? 'Token 代际生命周期' : '当前活跃授权'}</h2>
            <p class="panel__sub">${isPlatform ? '实时追踪每次续签、移交与 RT 回传' : '本租户正在生效的设备授权'}</p>
          </div>
          <button type="button" class="btn btn--sm" data-goto-tab="${isPlatform ? 'audit' : 'grants'}">查看全部</button>
        </div>
        ${isPlatform
          ? (recentToken.length === 0
            ? `<div class="empty"><div class="empty__title">暂无 Token 事件</div><div class="empty__desc">账号接入或发生续签、租约移交后会在此显示代际变更。</div></div>`
            : `<div class="table-wrap"><table>
                <thead><tr><th>账号 / 代际</th><th>类型</th><th>时间</th></tr></thead>
                <tbody>
                  ${recentToken.map((ev) => `<tr>
                    <td><div class="cell-main">${esc(ev.accountLabel)} <span class="mono muted">Gen #${ev.generation}</span></div><div class="cell-sub">${esc(ev.detail)}</div></td>
                    <td><span class="badge ${ev.kind === 'error' || ev.kind === 'revoke' ? 'badge--danger' : 'badge--neutral'}">${esc(eventKindLabel(ev.kind))}</span></td>
                    <td class="num muted">${esc(fmtRelative(ev.at))}</td>
                  </tr>`).join('')}
                </tbody>
              </table></div>`)
          : (snap.grants.length === 0
            ? `<div class="empty"><div class="empty__title">暂无活跃授权</div><div class="empty__desc">前往授权与租约页为在线设备分配账号。</div></div>`
            : `<div class="table-wrap"><table>
                <thead><tr><th>账号 / 设备</th><th>模式</th><th>剩余时间</th></tr></thead>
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
              <input type="search" class="input input--search" id="acc-search" placeholder="搜索标签、邮箱或套餐…" value="${esc(state.accountSearch)}">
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
         <div class="empty__title">${snap.accounts.length === 0 ? '尚未接入任何 ChatGPT / Codex 账号' : '没有匹配的账号'}</div>
         <div class="empty__desc">${snap.accounts.length === 0 ? '支持设备码登录（服务器免浏览器）、1455 回调 URL 粘贴或直接导入 auth.json。' : '请尝试调整筛选状态或搜索关键词。'}</div>
         ${snap.accounts.length === 0 ? '<button type="button" class="btn btn--primary" data-action="open-onboard">立即接入账号</button>' : ''}
       </div>`
    : `<div class="table-wrap"><table>
        <thead>
          <tr>
            <th>账号与套餐</th>
            <th>模式与刷新权</th>
            <th>代际与 AT 剩余</th>
            <th>5h / 7d 额度</th>
            <th>共享与归属池</th>
            <th class="actions-heading">操作</th>
          </tr>
        </thead>
        <tbody>
          ${filtered.map((a) => {
            const mm = accountModeMeta(a.mode);
            const owner = fmtOwner(a.refreshOwner, devicesById);
            const poolNames = (a.poolIds || []).map((pid) => (poolsById.get(pid) ? poolsById.get(pid).name : pid));
            const canServerRefresh = a.refreshOwner === 'server' && a.hasRefreshToken && (a.mode === 'idle' || a.mode === 'shared');
            return `<tr>
              <td>
                <div class="cell-main">${esc(a.label)} ${a.planType ? `<span class="badge badge--neutral">${esc(a.planType)}</span>` : ''}</div>
                <div class="cell-sub mono">${esc(a.email || '未解析邮箱')}</div>
                ${a.proxyUrl ? `<div class="cell-sub mono">代理: ${esc(a.proxyUrl)}</div>` : ''}
                ${a.lastError ? `<div class="cell-error">${esc(a.lastError)}</div>` : ''}
              </td>
              <td>
                <div><span class="badge ${mm.cls}">${esc(mm.label)}</span></div>
                <div class="owner ${owner.cls}">${esc(owner.text)}</div>
              </td>
              <td>
                <div class="cell-main mono">Gen #${a.generation} ${a.hasRefreshToken ? '' : '<span class="badge badge--warn">仅 AT</span>'}</div>
                <div class="cell-sub num">AT ${a.atExpiresAt ? esc(fmtRemaining(a.atExpiresAt)) : '未知'}</div>
                <div class="cell-sub">续签 ${esc(fmtRelative(a.lastRefreshAt))}</div>
              </td>
              <td>${renderQuotaMini(a.quota)}</td>
              <td>
                <div class="cell-main num">${a.activeGrants} / ${a.maxShared}</div>
                <div class="cell-sub">${poolNames.length ? esc(poolNames.join('、')) : '未分配池'}</div>
              </td>
              <td>
                <div class="row-actions">
                  ${a.mode === 'needs_relogin' || a.mode === 'lease_lost'
                    ? `<button type="button" class="btn btn--primary btn--sm" data-acc-reauth="${esc(a.id)}">重新登录</button>`
                    : ''}
                  <button type="button" class="btn btn--sm" data-acc-refresh="${esc(a.id)}" ${canServerRefresh ? '' : 'disabled title="仅服务端持有刷新权且含 RT 时可刷新"'}>续签</button>
                  <button type="button" class="btn btn--sm" data-acc-usage="${esc(a.id)}">测额</button>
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

// --- Tenants & Pools Tab ---

function renderTenantsAndPools(snap) {
  const poolsById = new Map(snap.pools.map((p) => [p.id, p]));
  const accsById = new Map(snap.accounts.map((a) => [a.id, a]));

  return `
    <div class="panel">
      <div class="panel__head">
        <div>
          <h2 class="panel__title">租户管理</h2>
          <p class="panel__sub">管理客户组织、套餐上限、到期时间与可访问的账号池</p>
        </div>
        <button type="button" class="btn btn--primary btn--sm" data-action="new-tenant">
          <svg class="icon"><use href="#i-plus"></use></svg><span>新建租户</span>
        </button>
      </div>
      ${snap.tenants.length === 0
        ? `<div class="empty"><div class="empty__title">还没有租户</div><div class="empty__desc">创建租户后会生成一次性租户管理员密钥，供客户登录自助门户。</div><button type="button" class="btn btn--primary" data-action="new-tenant">创建第一个租户</button></div>`
        : `<div class="table-wrap"><table>
            <thead><tr><th>租户与套餐</th><th>状态 / 到期</th><th>设备 / A共享 / B独占</th><th>关联账号池</th><th class="actions-heading">操作</th></tr></thead>
            <tbody>
              ${snap.tenants.map((t) => {
                const pNames = (t.poolIds || []).map((pid) => (poolsById.get(pid) ? poolsById.get(pid).name : pid));
                return `<tr>
                  <td>
                    <div class="cell-main">${esc(t.name)}</div>
                    <div class="cell-sub">${esc(t.planName)} · <span class="mono">${esc(shortID(t.id, 12))}</span></div>
                  </td>
                  <td>
                    <div><span class="badge ${t.status === 'active' ? 'badge--success' : 'badge--danger'}">${t.status === 'active' ? '正常' : '已暂停'}</span></div>
                    <div class="cell-sub num">${t.expiresAt ? esc(fmtDateTime(t.expiresAt)) : '永不过期'}</div>
                  </td>
                  <td class="num">
                    <div>设备 ${t.activeDevices} / ${t.maxDevices}</div>
                    <div class="cell-sub">A共享 ${t.activeShared}/${t.maxSharedGrants} · B独占 ${t.activeLeases}/${t.maxLeases}</div>
                  </td>
                  <td>${pNames.length ? esc(pNames.join('、')) : '<span class="muted">未关联</span>'}</td>
                  <td>
                    <div class="row-actions">
                      <button type="button" class="btn btn--sm" data-tenant-code="${esc(t.id)}">发注册码</button>
                      <button type="button" class="btn btn--sm" data-tenant-edit="${esc(t.id)}">编辑</button>
                      <button type="button" class="btn btn--ghost-danger btn--sm" data-tenant-rotate="${esc(t.id)}">重置密钥</button>
                    </div>
                  </td>
                </tr>`;
              }).join('')}
            </tbody>
          </table></div>`}
    </div>

    <div class="panel">
      <div class="panel__head">
        <div>
          <h2 class="panel__title">账号池</h2>
          <p class="panel__sub">将托管账号按套餐或用途编组后分配给租户</p>
        </div>
        <button type="button" class="btn btn--sm" data-action="new-pool">
          <svg class="icon"><use href="#i-plus"></use></svg><span>新建账号池</span>
        </button>
      </div>
      ${snap.pools.length === 0
        ? `<div class="empty"><div class="empty__title">尚未创建账号池</div><div class="empty__desc">账号池用于控制租户自助门户可见和可分配的账号范围。</div><button type="button" class="btn" data-action="new-pool">新建账号池</button></div>`
        : `<div class="table-wrap"><table>
            <thead><tr><th>名称与说明</th><th>包含账号</th><th class="actions-heading">操作</th></tr></thead>
            <tbody>
              ${snap.pools.map((p) => {
                const names = (p.accountIds || []).map((aid) => (accsById.get(aid) ? accsById.get(aid).label : shortID(aid, 10)));
                return `<tr>
                  <td>
                    <div class="cell-main">${esc(p.name)}</div>
                    <div class="cell-sub">${esc(p.description || '无说明')}</div>
                  </td>
                  <td>
                    <div class="cell-main num">${names.length} 个账号</div>
                    <div class="cell-sub">${names.length ? esc(names.slice(0, 6).join('、')) + (names.length > 6 ? '…' : '') : '空池'}</div>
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
  const grantByDev = new Map(snap.grants.map((g) => [g.deviceId, g]));

  return `
    <div class="panel">
      <div class="panel__head">
        <div>
          <h2 class="panel__title">已登记客户端设备</h2>
          <p class="panel__sub">每台设备使用独立 Ed25519 mTLS 证书接入长连接；吊销立即断开并清除本地托管文件</p>
        </div>
        <button type="button" class="btn btn--primary btn--sm" data-action="open-enroll">
          <svg class="icon"><use href="#i-plus"></use></svg><span>生成一次性注册码</span>
        </button>
      </div>
      ${snap.devices.length === 0
        ? `<div class="empty"><div class="empty__title">暂无已登记设备</div><div class="empty__desc">先生成一个 10 分钟有效的一次性注册码，再在目标电脑上运行 accts-agent enroll。</div><button type="button" class="btn btn--primary" data-action="open-enroll">生成注册码</button></div>`
        : `<div class="table-wrap"><table>
            <thead><tr><th>设备与系统</th><th>在线状态</th><th>桌面端与 Codex 环境</th><th>当前绑定授权</th><th>证书指纹</th><th class="actions-heading">操作</th></tr></thead>
            <tbody>
              ${snap.devices.map((d) => {
                const g = grantByDev.get(d.id);
                const ai = d.appInfo || {};
                const appParts = [];
                if (ai.desktopAppName) appParts.push(`${ai.desktopAppName} ${ai.desktopAppVersion || ''}`.trim());
                if (ai.codexCliVersion) appParts.push(`CLI ${ai.codexCliVersion}`);
                const dotCls = d.status === 'revoked' ? 'dot--revoked' : d.online ? 'dot--online' : 'dot--offline';
                const stText = d.status === 'revoked' ? '已永久吊销' : d.online ? '长连接在线' : `离线 (${fmtRelative(d.lastSeenAt)})`;
                return `<tr>
                  <td>
                    <div class="cell-main">${esc(d.name)}</div>
                    <div class="cell-sub">${esc(d.tenantName)} · ${esc(d.os || '?')}/${esc(d.arch || '?')} ${d.hostname ? `· ${esc(d.hostname)}` : ''}</div>
                  </td>
                  <td>
                    <div class="cell-status">
                      <span class="dot ${dotCls}"></span>
                      <span>${esc(stText)}</span>
                    </div>
                  </td>
                  <td>
                    <div class="cell-main">${appParts.length ? esc(appParts.join(' · ')) : '<span class="muted">未上报</span>'}</div>
                    <div class="cell-sub mono">${ai.desktopBundleId ? esc(ai.desktopBundleId) : ''}${ai.codexHomes && ai.codexHomes.length ? ` · ${esc(ai.codexHomes[0])}` : ''}</div>
                  </td>
                  <td>
                    ${g
                      ? `<div><span class="badge ${grantKindMeta(g.kind).cls}">${grantKindMeta(g.kind).label}</span></div><div class="cell-sub">${esc(g.accountLabel)}</div>`
                      : '<span class="muted">未分配</span>'}
                  </td>
                  <td class="mono muted">${d.certFingerprint ? esc(shortID(d.certFingerprint, 14)) : '—'}</td>
                  <td>
                    <div class="row-actions">
                      ${d.status === 'active'
                        ? `<button type="button" class="btn btn--ghost-danger btn--sm" data-dev-revoke="${esc(d.id)}">吊销设备</button>`
                        : '<span class="muted">不可恢复</span>'}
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
  const accsById = new Map(snap.accounts.map((a) => [a.id, a]));

  return `
    <div class="panel">
      <div class="panel__head">
        <div>
          <h2 class="panel__title">活跃授权与独占租约</h2>
          <p class="panel__sub">每台设备同一时刻最多持有 1 个授权，避免本地 ~/.codex/auth.json 写入冲突</p>
        </div>
        <button type="button" class="btn btn--primary btn--sm" data-action="open-grant">
          <svg class="icon"><use href="#i-plus"></use></svg><span>发放授权 / 租约</span>
        </button>
      </div>
      ${snap.grants.length === 0
        ? `<div class="empty"><div class="empty__title">当前没有生效中的授权</div><div class="empty__desc">为在线设备分配 A 模式共享 AT 或 B 模式独占租约，Agent 将自动实时落盘。</div><button type="button" class="btn btn--primary" data-action="open-grant">发放授权</button></div>`
        : `<div class="table-wrap"><table>
            <thead><tr><th>账号 / 租户</th><th>目标设备</th><th>模式与状态</th><th>代际同步</th><th>到期倒计时</th><th class="actions-heading">操作</th></tr></thead>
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
                    <div class="cell-sub">${esc(g.accountEmail)} · ${esc(g.tenantName)}</div>
                  </td>
                  <td>
                    <div class="cell-main cell-status">
                      <span class="dot ${g.deviceOnline ? 'dot--online' : 'dot--offline'}"></span>
                      <span>${esc(g.deviceName)}</span>
                    </div>
                    <div class="cell-sub">${g.deviceOnline ? '在线可实时推送' : '离线（上线后自动补发）'}</div>
                  </td>
                  <td>
                    <div class="cell-badges">
                      <span class="badge ${km.cls}">${km.label}</span>
                      <span class="badge ${sm.cls}">${esc(sm.label)}</span>
                    </div>
                  </td>
                  <td class="mono">
                    <div>Ack #${g.lastAckGeneration} / Gen #${targetGen || '?'}</div>
                    <div class="cell-sub">${synced ? '已同步最新代际' : '待设备确认'}</div>
                  </td>
                  <td class="num">
                    <div>${esc(fmtRemaining(g.endsAt))}</div>
                    <div class="cell-sub">${esc(fmtDateTime(g.endsAt))}</div>
                  </td>
                  <td>
                    <div class="row-actions">
                      ${g.kind === 'share'
                        ? `<button type="button" class="btn btn--sm" data-grant-rotate="${esc(g.id)}">一键换号</button>
                           <button type="button" class="btn btn--ghost-danger btn--sm" data-grant-release="${esc(g.id)}" data-grant-kind="share">收回</button>`
                        : `<button type="button" class="btn btn--sm" data-grant-release="${esc(g.id)}" data-grant-kind="lease" data-grant-online="${g.deviceOnline ? '1' : '0'}">${g.status === 'returning' ? '再次催还 / 强收' : '归还 / 收回'}</button>`}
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
            <input type="search" class="input input--search" id="audit-search" placeholder="筛选动作、账号或操作者…" value="${esc(state.auditSearch)}">
          </div>
        </div>
        <div id="audit-table-slot"></div>
      </div>
    `;
  }
  $('#audit-filters').innerHTML = `
    ${snap.role === 'platform' ? `<button type="button" class="segmented__item ${state.auditSubTab === 'token' ? 'is-active' : ''}" data-audit-sub="token">Token 生命周期 (${snap.tokenEvents.length})</button>` : ''}
    <button type="button" class="segmented__item ${state.auditSubTab === 'audit' ? 'is-active' : ''}" data-audit-sub="audit">系统审计日志 (${snap.auditLogs.length})</button>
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
      ? `<div class="empty"><div class="empty__title">暂无匹配的 Token 生命周期事件</div></div>`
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
      ? `<div class="empty"><div class="empty__title">暂无匹配的审计记录</div></div>`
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
        toast(`账号 ${result.email || result.accountId} 接入成功`, 'success');
        closeModal();
        refreshState(true);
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
  const isReauth = Boolean(reauthAccount);
  const defaultLabel = reauthAccount ? reauthAccount.label : '';
  const defaultProxy = reauthAccount ? reauthAccount.proxyUrl : '';
  const defaultMax = reauthAccount ? reauthAccount.maxShared : 5;

  openModal(
    isReauth ? `重新登录账号 · ${reauthAccount.label}` : '接入 ChatGPT / Codex 账号',
    `
      <div class="form-stack">
        ${isReauth ? `<div class="banner banner--info"><div class="banner__body">重新登录完成后将重置代际并恢复为空闲状态，同时后台自动尝试吊销旧 RT。</div></div>` : ''}
        <div class="segmented" id="onboard-tabs">
          <button type="button" class="segmented__item is-active" data-m="device">设备码登录 (推荐)</button>
          <button type="button" class="segmented__item" data-m="pkce">1455 回调 URL</button>
          <button type="button" class="segmented__item" data-m="import">导入 auth.json</button>
        </div>

        <div class="form-grid">
          <div class="field">
            <label class="field__label" for="ob-label">账号备注标签</label>
            <input id="ob-label" class="input" value="${esc(defaultLabel)}" placeholder="留空则默认使用账号邮箱">
          </div>
          <div class="field">
            <label class="field__label" for="ob-max">A 模式共享上限</label>
            <input id="ob-max" class="input num" type="number" min="1" max="1000" value="${defaultMax}">
          </div>
        </div>

        <div class="field">
          <label class="field__label" for="ob-proxy">固定出口代理（可选）</label>
          <input id="ob-proxy" class="input mono" value="${esc(defaultProxy)}" placeholder="例如 http://user:pass@10.0.0.2:7890 或 socks5://...">
          <span class="field__hint">建议为每个账号绑定固定代理 IP，降低多端触发上游风控概率。</span>
        </div>

        <div id="ob-stage"></div>
        <div id="ob-err" class="form-error" role="alert" hidden></div>
      </div>
    `,
    `<button type="button" class="btn" id="ob-close">关闭</button>`
  );

  $('#ob-close').addEventListener('click', closeModal);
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
    maxShared: Number($('#ob-max').value) || 5,
    reauthAccountId: reauthAccount ? reauthAccount.id : '',
  });

  function renderStage() {
    errEl.hidden = true;
    if (method === 'device') {
      stage.innerHTML = `
        <div class="form-stack">
          <p class="field__hint">无需服务端运行浏览器：生成 8 位设备码后，在任意电脑的浏览器中打开验证页登录即可自动完成。</p>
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
        setBusy(btn, true, '请求设备码中…');
        try {
          const res = await api.startDeviceLogin(commonPayload());
          if (!res.flowId) throw new Error('服务端未返回设备码登录流程 ID');
          const url = safeOAuthURL(res.verificationUrl);
          // The server may have started its poll after the dialog was dismissed.
          if (!btn.isConnected || !url) {
            cancelDeviceFlow(res.flowId);
            if (btn.isConnected) showErr('设备验证地址不受信任，已停止登录。');
            return;
          }
          box.hidden = false;
          box.innerHTML = `
            <div class="highlight-code">
              <div>
                <div class="field__hint">设备验证码（点击右侧复制）</div>
                <div class="highlight-code__val">${esc(res.userCode)}</div>
              </div>
              <button type="button" class="btn btn--sm" id="btn-copy-uc">复制验证码</button>
            </div>
            <div class="toolbar">
              <a class="btn btn--primary" href="${esc(url)}" target="_blank" rel="noopener noreferrer">打开 OpenAI 设备验证页</a>
              <button type="button" class="btn btn--ghost-danger btn--sm" id="btn-cancel-device">取消轮询</button>
            </div>
            <div class="field__hint" id="device-poll-status">正在等待你在浏览器中完成授权（每 3 秒自动检查）…</div>
          `;
          $('#btn-copy-uc').addEventListener('click', async () => {
            if (await copyText(res.userCode)) toast('已复制设备验证码', 'success');
          });
          $('#btn-cancel-device').addEventListener('click', () => {
            stopDeviceFlowPoll();
            box.textContent = '已停止检查本次设备码登录。';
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
          <p class="field__hint">生成官方 Codex PKCE 授权链接；在浏览器登录完成后会跳转到无法访问的 localhost:1455/auth/callback?... 地址，将该地址整条复制粘贴回来即可。</p>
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
            showErr('授权地址不受信任，已停止登录。');
            return;
          }
          box.hidden = false;
          box.innerHTML = `
            <div class="toolbar">
              <a class="btn btn--primary btn--sm" href="${esc(url)}" target="_blank" rel="noopener noreferrer">在浏览器打开授权页</a>
              <button type="button" class="btn btn--sm" id="btn-copy-auth-url">复制授权链接</button>
            </div>
            <div class="field">
              <label class="field__label" for="pkce-callback">粘贴 localhost:1455 完整回调地址</label>
              <input id="pkce-callback" class="input mono" placeholder="http://localhost:1455/auth/callback?code=...&state=...">
            </div>
            <div><button type="button" class="btn btn--primary" id="btn-complete-pkce">提交回调并换取凭据</button></div>
          `;
          $('#btn-copy-auth-url').addEventListener('click', async () => {
            if (await copyText(url)) toast('已复制授权链接', 'success');
          });
          $('#btn-complete-pkce').addEventListener('click', async (cev) => {
            errEl.hidden = true;
            const cb = $('#pkce-callback').value.trim();
            if (!cb) {
              showErr('请先粘贴完整的 1455 回调 URL');
              return;
            }
            const cbtn = cev.currentTarget;
            setBusy(cbtn, true, '换取令牌中…');
            try {
              const done = await api.completePKCE({ flowId: res.flowId, callbackUrl: cb });
              if (!cbtn.isConnected) return;
              toast(`账号 ${done.email || done.accountId} 接入成功`, 'success');
              closeModal();
              await refreshState(true);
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
              <label class="field__label" for="imp-payload">粘贴 auth.json 或 sub2api 导出 JSON（支持数组批量导入）</label>
              <label class="btn btn--sm">
                选择 .json 文件
                <input type="file" id="imp-file" accept=".json,application/json" hidden>
              </label>
            </div>
            <textarea id="imp-payload" class="textarea" placeholder='{"auth_mode":"chatgpt","tokens":{"access_token":"...","refresh_token":"...","id_token":"..."}}'></textarea>
          </div>
          <label class="checkbox-row">
            <input type="checkbox" id="imp-force" checked>
            <span>导入时立即强制刷新一次 refresh_token（推荐：使旧客户端失效，确保本服务端成为唯一刷新权持有者）</span>
          </label>
          <div><button type="button" class="btn btn--primary" id="btn-submit-import">导入到加密保险库</button></div>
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
          showErr('请粘贴或选择有效的 JSON 凭据');
          return;
        }
        const btn = iev.currentTarget;
        setBusy(btn, true, '正在导入…');
        try {
          const res = await api.importAccounts({
            ...commonPayload(),
            forceRefresh: $('#imp-force').checked,
            payload,
          });
          if (!btn.isConnected) return;
          toast(`成功导入 ${(res.imported && res.imported.length) || 1} 个账号`, 'success');
          closeModal();
          await refreshState(true);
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
  openModal(
    `编辑账号 · ${acc.label}`,
    `
      <form id="edit-acc-form" class="form-stack">
        <div class="form-grid">
          <div class="field">
            <label class="field__label" for="ea-label">账号标签</label>
            <input id="ea-label" class="input" required value="${esc(acc.label)}">
          </div>
          <div class="field">
            <label class="field__label" for="ea-max">A 模式最大共享数</label>
            <input id="ea-max" class="input num" type="number" min="1" max="1000" value="${acc.maxShared}">
          </div>
        </div>
        <div class="field">
          <label class="field__label" for="ea-proxy">绑定出口代理 URL</label>
          <input id="ea-proxy" class="input mono" value="${esc(acc.proxyUrl || '')}" placeholder="留空直连">
        </div>
        <div class="field">
          <span class="field__label">所属账号池</span>
          ${pools.length === 0
            ? '<span class="field__hint">暂无账号池，可先在「租户与账号池」页创建。</span>'
            : `<div class="check-list">
                ${pools.map((p) => `<label class="checkbox-row"><input type="checkbox" name="poolIds" value="${esc(p.id)}" ${selected.has(p.id) ? 'checked' : ''}><span>${esc(p.name)}</span></label>`).join('')}
              </div>`}
        </div>
        <div id="ea-err" class="form-error" hidden></div>
      </form>
    `,
    `<button type="button" class="btn" id="ea-cancel">取消</button>
     <button type="submit" form="edit-acc-form" class="btn btn--primary" id="ea-save">保存修改</button>`
  );
  $('#ea-cancel').addEventListener('click', closeModal);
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
        maxShared: Number($('#ea-max').value) || 5,
        poolIds,
      });
      toast('账号配置已更新', 'success');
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

function openTenantModal(existing = null) {
  const pools = state.snap.pools || [];
  const selected = new Set((existing && existing.poolIds) || []);
  const originalExpiry = existing?.expiresAt || '';
  const expDate = originalExpiry.slice(0, 10);
  openModal(
    existing ? `编辑租户 · ${existing.name}` : '新建租户',
    `
      <form id="tenant-form" class="form-stack">
        <div class="form-grid">
          <div class="field">
            <label class="field__label" for="tf-name">租户名称</label>
            <input id="tf-name" class="input" required value="${esc(existing ? existing.name : '')}" placeholder="例如 Acme 研发部">
          </div>
          <div class="field">
            <label class="field__label" for="tf-plan">套餐名称</label>
            <input id="tf-plan" class="input" value="${esc(existing ? existing.planName : 'Team Pro')}">
          </div>
        </div>
        <div class="form-grid">
          <div class="field">
            <label class="field__label" for="tf-dev">最大设备数</label>
            <input id="tf-dev" class="input num" type="number" min="1" value="${existing ? existing.maxDevices : 10}">
          </div>
          <div class="field">
            <label class="field__label" for="tf-exp">套餐到期日期（留空永久）</label>
            <input id="tf-exp" class="input" type="date" value="${esc(expDate)}">
          </div>
        </div>
        <div class="form-grid">
          <div class="field">
            <label class="field__label" for="tf-share">A 模式共享上限</label>
            <input id="tf-share" class="input num" type="number" min="0" value="${existing ? existing.maxSharedGrants : 10}">
          </div>
          <div class="field">
            <label class="field__label" for="tf-lease">B 模式独占租约上限</label>
            <input id="tf-lease" class="input num" type="number" min="0" value="${existing ? existing.maxLeases : 2}">
          </div>
        </div>
        ${existing ? `
        <div class="field">
          <label class="field__label" for="tf-status">租户状态</label>
          <select id="tf-status" class="select">
            <option value="active" ${existing.status === 'active' ? 'selected' : ''}>正常 (active)</option>
            <option value="suspended" ${existing.status === 'suspended' ? 'selected' : ''}>暂停服务 (suspended)</option>
          </select>
        </div>` : ''}
        <div class="field">
          <span class="field__label">授权使用的账号池</span>
          ${pools.length === 0
            ? '<span class="field__hint">暂无账号池。</span>'
            : `<div class="check-list">
                ${pools.map((p) => `<label class="checkbox-row"><input type="checkbox" name="poolIds" value="${esc(p.id)}" ${selected.has(p.id) ? 'checked' : ''}><span>${esc(p.name)}</span></label>`).join('')}
              </div>`}
        </div>
        <div id="tf-err" class="form-error" hidden></div>
      </form>
    `,
    `<button type="button" class="btn" id="tf-cancel">取消</button>
     <button type="submit" form="tenant-form" class="btn btn--primary" id="tf-save">${existing ? '保存修改' : '创建并生成密钥'}</button>`
  );
  $('#tf-cancel').addEventListener('click', closeModal);
  $('#tenant-form').addEventListener('submit', async (e) => {
    e.preventDefault();
    const errEl = $('#tf-err');
    errEl.hidden = true;
    const btn = $('#tf-save');
    const editedDate = $('#tf-exp').value;
    const poolIds = [...document.querySelectorAll('#tenant-form input[name="poolIds"]:checked')].map((el) => el.value);
    const payload = {
      name: $('#tf-name').value.trim(),
      planName: $('#tf-plan').value.trim(),
      maxDevices: Number($('#tf-dev').value) || 10,
      maxSharedGrants: Number($('#tf-share').value) || 0,
      maxLeases: Number($('#tf-lease').value) || 0,
      expiresAt: editedDate === expDate ? originalExpiry : editedDate,
      poolIds,
    };
    if (existing) payload.status = $('#tf-status').value;

    setBusy(btn, true, '提交中…');
    try {
      if (existing) {
        await api.updateTenant(existing.id, payload);
        toast('租户信息已保存', 'success');
        if (btn.isConnected) closeModal();
        await refreshState(true);
      } else {
        setModalLocked(true);
        $('#tf-cancel').disabled = true;
        const res = await api.createTenant(payload);
        if (!btn.isConnected) return;
        openOneTimeSecretModal(`租户「${payload.name}」管理员密钥`, res.key, '此密钥仅展示一次，请立即复制并安全交付给客户，用于在客户门户 (/portal/) 或控制台登录。');
        refreshState(true);
      }
    } catch (err) {
      if (!btn.isConnected) return;
      setModalLocked(false);
      $('#tf-cancel').disabled = false;
      errEl.textContent = err.message;
      errEl.hidden = false;
    } finally {
      setBusy(btn, false);
    }
  });
}

function openOneTimeSecretModal(title, secret, note) {
  openModal(
    title,
    `
      <div class="form-stack">
        <div class="banner banner--info"><div class="banner__body">${esc(note)}</div></div>
        <div class="highlight-code">
          <div class="highlight-code__val highlight-code__val--sm">${esc(secret)}</div>
          <button type="button" class="btn btn--primary btn--sm" id="btn-copy-secret">复制密钥</button>
        </div>
      </div>
    `,
    `<button type="button" class="btn btn--primary" id="btn-secret-done">我已妥善保存</button>`,
    { locked: true }
  );
  $('#btn-copy-secret').addEventListener('click', async () => {
    if (await copyText(secret)) toast('密钥已复制到剪贴板', 'success');
  });
  $('#btn-copy-secret').focus();
  $('#btn-secret-done').addEventListener('click', () => {
    setModalLocked(false);
    closeModal();
  });
}

function openPoolModal(existing = null) {
  const accounts = state.snap.accounts || [];
  const selected = new Set((existing && existing.accountIds) || []);
  openModal(
    existing ? `编辑账号池 · ${existing.name}` : '新建账号池',
    `
      <form id="pool-form" class="form-stack">
        <div class="field">
          <label class="field__label" for="pf-name">账号池名称</label>
          <input id="pf-name" class="input" required value="${esc(existing ? existing.name : '')}" placeholder="例如 Plus 共享池">
        </div>
        <div class="field">
          <label class="field__label" for="pf-desc">说明</label>
          <input id="pf-desc" class="input" value="${esc(existing ? existing.description : '')}" placeholder="可选备注">
        </div>
        <div class="field">
          <span class="field__label">勾选池内账号</span>
          ${accounts.length === 0
            ? '<span class="field__hint">暂无可分配账号。</span>'
            : `<div class="check-list">
                ${accounts.map((a) => `<label class="checkbox-row"><input type="checkbox" name="accountIds" value="${esc(a.id)}" ${selected.has(a.id) ? 'checked' : ''}><span>${esc(a.label)} (${esc(a.planType || a.mode)})</span></label>`).join('')}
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
    const payload = { name: $('#pf-name').value.trim(), description: $('#pf-desc').value.trim(), accountIds };
    setBusy(btn, true, '保存中…');
    try {
      if (existing) {
        await api.updatePool(existing.id, payload);
        toast('账号池已更新', 'success');
      } else {
        await api.createPool(payload);
        toast('账号池已创建', 'success');
      }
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

function openEnrollCodeModal(preselectTenantId = '') {
  const snap = state.snap;
  const isPlatform = snap.role === 'platform';
  const tenants = snap.tenants || [];
  if (isPlatform && tenants.length === 0) {
    toast('请先创建至少一个租户后再生成设备注册码', 'error');
    return;
  }
  const initialTenant = preselectTenantId || (tenants[0] ? tenants[0].id : snap.tenantId);

  openModal(
    '生成一次性设备注册码',
    `
      <div class="form-stack">
        ${isPlatform ? `
        <div class="field">
          <label class="field__label" for="ec-tenant">目标租户</label>
          <select id="ec-tenant" class="select">
            ${tenants.map((t) => `<option value="${esc(t.id)}" ${t.id === initialTenant ? 'selected' : ''}>${esc(t.name)} (${t.activeDevices}/${t.maxDevices})</option>`).join('')}
          </select>
        </div>` : ''}
        <div class="field">
          <label class="field__label" for="ec-label">设备备注（仅用于生成示例命令）</label>
          <input id="ec-label" class="input" value="研发工作站" placeholder="例如 MacBook Pro">
        </div>
        <div><button type="button" class="btn btn--primary" id="btn-gen-code">生成 10 分钟一次性注册码</button></div>
        <div id="ec-result" hidden class="form-stack"></div>
        <div id="ec-err" class="form-error" hidden></div>
      </div>
    `,
    `<button type="button" class="btn" id="ec-close">关闭</button>`
  );
  $('#ec-close').addEventListener('click', closeModal);
  $('#btn-gen-code').addEventListener('click', async (ev) => {
    const errEl = $('#ec-err');
    errEl.hidden = true;
    const btn = ev.currentTarget;
    const tenantId = isPlatform ? $('#ec-tenant').value : snap.tenantId;
    const label = $('#ec-label').value.trim() || '我的工作站';
    setBusy(btn, true, '生成中…');
    try {
      const res = await api.createCode({ tenantId, label });
      if (!btn.isConnected) return;
      renderEnrollment($('#ec-result'), snap.agentEndpoint, res, label, toast);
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
  const busyDeviceIds = new Set(snap.grants.map((g) => g.deviceId));
  const freeDevices = snap.devices.filter((d) => d.status === 'active' && !busyDeviceIds.has(d.id));
  let kind = 'share';
  let minutes = 1440;

  function renderForm(accountId = '', deviceId = '') {
    const eligibleAccounts = snap.accounts.filter((a) => {
      if (a.refreshOwner !== 'server') return false;
      if (kind === 'share') return (a.mode === 'idle' || a.mode === 'shared') && a.activeGrants < a.maxShared;
      return a.mode === 'idle' && a.hasRefreshToken;
    });

    openModal(
      '发放授权 / 独占租约',
      `
        <form id="grant-form" class="form-stack">
          <div class="field">
            <span class="field__label">分发模式</span>
            <div class="segmented" id="gr-kind">
              <button type="button" class="segmented__item ${kind === 'share' ? 'is-active' : ''}" data-k="share">模式 A · 共享下发 AT</button>
              <button type="button" class="segmented__item ${kind === 'lease' ? 'is-active' : ''}" data-k="lease">模式 B · 独占租约 (移交 RT)</button>
            </div>
            <span class="field__hint">${kind === 'share'
              ? '服务端集中续签并推送 AT；设备不持有真实 RT，多台设备可共享同一账号。'
              : '发放前服务端先强制刷新一代新凭据并转交唯一设备，租约期间服务端暂停刷新。仅空闲且含 RT 的账号可选。'}</span>
          </div>

          <div class="field">
            <label class="field__label" for="gr-acc">选择托管账号 (${eligibleAccounts.length} 个可用)</label>
            <select id="gr-acc" class="select" required>
              ${accountId && eligibleAccounts.length && !eligibleAccounts.some((a) => a.id === accountId)
                ? '<option value="">原账号不适用于此模式，请重新选择</option>' : ''}
              ${eligibleAccounts.length === 0
                ? '<option value="">暂无满足条件的账号</option>'
                : eligibleAccounts.map((a) => `<option value="${esc(a.id)}" ${a.id === accountId ? 'selected' : ''}>${esc(a.label)} · ${esc(a.email || '未知邮箱')} (${esc(accountModeMeta(a.mode).label)}, ${a.activeGrants}/${a.maxShared})</option>`).join('')}
            </select>
          </div>

          <div class="field">
            <label class="field__label" for="gr-dev">选择空闲设备 (${freeDevices.length} 台可用)</label>
            <select id="gr-dev" class="select" required>
              ${freeDevices.length === 0
                ? '<option value="">暂无空闲活跃设备</option>'
                : freeDevices.map((d) => `<option value="${esc(d.id)}" ${d.id === deviceId ? 'selected' : ''}>${esc(d.name)} · ${esc(d.tenantName)} ${d.online ? '(在线)' : '(离线)'}</option>`).join('')}
            </select>
          </div>

          <div class="field">
            <span class="field__label">有效时长</span>
            <div class="segmented" id="gr-presets">
              ${[[60, '1 小时'], [360, '6 小时'], [1440, '24 小时'], [10080, '7 天'], [43200, '30 天']].map(([m, lbl]) =>
                `<button type="button" class="segmented__item ${minutes === m ? 'is-active' : ''}" data-min="${m}">${lbl}</button>`
              ).join('')}
            </div>
            <input id="gr-minutes" class="input num" type="number" min="1" max="43200" value="${minutes}">
          </div>

          <div id="gr-err" class="form-error" hidden></div>
        </form>
      `,
      `<button type="button" class="btn" id="gr-cancel">取消</button>
       <button type="submit" form="grant-form" class="btn btn--primary" id="gr-submit" ${eligibleAccounts.length && freeDevices.length ? '' : 'disabled'}>确认发放</button>`
    );

    $('#gr-cancel').addEventListener('click', closeModal);
    $('#gr-kind').addEventListener('click', (e) => {
      const b = e.target.closest('[data-k]');
      if (!b || b.dataset.k === kind || $('#gr-submit').dataset.origText) return;
      kind = b.dataset.k;
      minutes = Number($('#gr-minutes').value);
      renderForm($('#gr-acc').value || accountId, $('#gr-dev').value);
    });
    $('#gr-presets').addEventListener('click', (e) => {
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
      setBusy(btn, true, kind === 'lease' ? '强刷并移交中…' : '下发中…');
      try {
        const res = await api.createGrant({
          accountId: $('#gr-acc').value,
          deviceId: $('#gr-dev').value,
          kind,
          minutes: Number($('#gr-minutes').value) || 60,
        });
        toast(res.pushed ? `授权已发放并实时推送至设备 (Gen #${res.generation})` : `授权已创建 (Gen #${res.generation})，设备上线后自动同步`, 'success');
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
    return;
  }

  const gotoTab = e.target.closest('[data-goto-tab]');
  if (gotoTab) {
    state.tab = gotoTab.dataset.gotoTab;
    renderAll();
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
    else if (act === 'open-enroll') openEnrollCodeModal();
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
      title: `标记租约失联 · ${acc.label}`,
      message: '将立即中止当前独占租约并锁定该账号刷新权，随后需通过重新登录作废旧 RT。',
      confirmLabel: '确认标记失联',
      withReason: true,
      onConfirm: async (reason) => {
        await api.markAccountLost(acc.id, reason);
        toast('已标记为 lease_lost，请尽快重新登录该账号', 'success');
      },
    });
    return;
  }

  const delAccBtn = e.target.closest('[data-acc-del]');
  if (delAccBtn) {
    const acc = snap.accounts.find((a) => a.id === delAccBtn.dataset.accDel);
    if (!acc) return;
    openConfirmDialog({
      title: `删除账号 · ${acc.label}`,
      message: '将永久从加密保险库删除该账号及其生命周期日志，操作不可撤销。',
      confirmLabel: '永久删除',
      onConfirm: async () => {
        await api.deleteAccount(acc.id);
        toast('账号已删除', 'success');
      },
    });
    return;
  }

  // Tenant & Pool actions
  const tenCodeBtn = e.target.closest('[data-tenant-code]');
  if (tenCodeBtn) {
    openEnrollCodeModal(tenCodeBtn.dataset.tenantCode);
    return;
  }
  const tenEditBtn = e.target.closest('[data-tenant-edit]');
  if (tenEditBtn) {
    const t = snap.tenants.find((x) => x.id === tenEditBtn.dataset.tenantEdit);
    if (t) openTenantModal(t);
    return;
  }
  const tenRotBtn = e.target.closest('[data-tenant-rotate]');
  if (tenRotBtn) {
    const t = snap.tenants.find((x) => x.id === tenRotBtn.dataset.tenantRotate);
    if (!t) return;
    openConfirmDialog({
      title: `重置租户密钥 · ${t.name}`,
      message: '重置后旧密钥及该租户所有已登录的浏览器会话将立即失效。',
      confirmLabel: '确认重置',
      lockPending: true,
      onConfirm: async () => {
        const confirm = $('#cfm-ok');
        const res = await api.rotateTenantKey(t.id);
        if (!confirm.isConnected) return;
        openOneTimeSecretModal(`租户「${t.name}」新密钥`, res.key, '旧密钥已失效。请立即保存并交付新密钥。');
        return true;
      },
    });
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
      title: `删除账号池 · ${p.name}`,
      message: '仅删除编组关系，不会删除池内托管账号或已有授权。',
      confirmLabel: '确认删除',
      onConfirm: async () => {
        await api.deletePool(p.id);
        toast('账号池已删除', 'success');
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
      title: `永久吊销设备 · ${d.name}`,
      message: '该设备的 mTLS 证书将永久失效，在线连接立即断开并清除本地托管文件。若该设备正持有独占租约，对应账号将进入 lease_lost 等待重登。',
      confirmLabel: '确认吊销',
      withReason: true,
      onConfirm: async (reason) => {
        await api.revokeDevice(d.id, reason);
        toast('设备已吊销', 'success');
      },
    });
    return;
  }

  // Grant rotate / release
  const rotGrantBtn = e.target.closest('[data-grant-rotate]');
  if (rotGrantBtn) {
    setBusy(rotGrantBtn, true, '换号中');
    try {
      await api.rotateGrant(rotGrantBtn.dataset.grantRotate);
      toast('已切换至池内其他健康共享账号并推送至设备', 'success');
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
    const online = relGrantBtn.dataset.grantOnline === '1';

    if (gKind === 'share') {
      openConfirmDialog({
        title: '收回 A 模式共享授权',
        message: '将停止向该设备推送新 AT 并下发本地文件清除指令（已下发 AT 在自然过期前仍可能有效）。',
        confirmLabel: '立即收回',
        onConfirm: async () => {
          await api.releaseGrant(gid, false);
          toast('共享授权已收回并发送清除指令', 'success');
        },
      });
    } else {
      openModal(
        '归还 / 收回 B 模式独占租约',
        `
          <div class="form-stack">
            <p>${online
              ? '目标设备当前在线：推荐先「发起优雅归还」，Agent 会回传最新轮换的 RT、清空本地 auth.json 并自动交回服务端刷新权。'
              : '目标设备当前离线：若选择「发起优雅归还」，设备重新上线时会自动回传并归还；若设备已丢失或急需止损，可选择「强制收回」。'}</p>
            <div class="banner banner--danger"><div class="banner__body">强制收回会将账号标记为 lease_lost，随后需在「账号托管」页重新登录该账号以吊销旧 RT。</div></div>
            <div id="rel-err" class="form-error" hidden></div>
          </div>
        `,
        `<button type="button" class="btn" id="rel-cancel">取消</button>
         <button type="button" class="btn btn--ghost-danger" id="rel-force">强制收回 (标记失联)</button>
         <button type="button" class="btn btn--primary" id="rel-graceful">发起优雅归还</button>`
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

boot();
