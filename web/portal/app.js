import { api, createStatePoller, setUnauthorizedHandler } from '../api.js';
import {
  esc,
  fmtDateTime,
  fmtRelative,
  fmtRemaining,
  accountModeMeta,
  grantKindMeta,
  grantStatusMeta,
  renderQuotaMini,
  renderEnrollment,
  createToaster,
  setBusy,
} from '../format.js';

const $ = (sel, root = document) => root.querySelector(sel);
const toast = createToaster($('#toast-region'));

const state = {
  snap: null,
  selectedTenantId: '',
  context: null,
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
  state.snap = null;
  state.selectedTenantId = '';
  state.context = null;
  $('#portal-content').replaceChildren();
  $('#portal-tenant-select').replaceChildren();
  $('#portal-tenant-name').textContent = '';
  $('#portal-tenant-meta').textContent = '';
  $('#portal-login-error').hidden = true;
  const key = $('#portal-key');
  key.type = 'password';
  key.value = '';
  showView('login');
  key.focus();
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
  const key = $('#portal-key').value.trim();
  errEl.hidden = true;
  if (!key) {
    errEl.textContent = '请输入租户密钥';
    errEl.hidden = false;
    return;
  }
  setBusy(btn, true, '登录中…');
  try {
    await api.login(key);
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

function enterPortal() {
  showView('app');
  render();
  poller.start();
}

$('#btn-portal-refresh').addEventListener('click', async () => {
  const btn = $('#btn-portal-refresh');
  setBusy(btn, true);
  await refresh(false);
  setBusy(btn, false);
});

$('#btn-portal-code').addEventListener('click', () => openEnrollModal());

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
  return {
    tenant,
    agentEndpoint: source.agentEndpoint,
    accounts: source.accounts.filter((a) => a.poolIds?.some((id) => pools.has(id))),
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
  $('#portal-tenant-name').textContent = tenant ? `${tenant.name} · 客户门户` : 'Oliver ACCTS · 客户门户';
  $('#portal-tenant-meta').textContent = tenant
    ? `${tenant.planName} · ${tenant.expiresAt ? `有效期至 ${fmtDateTime(tenant.expiresAt)}` : '长期有效'}`
    : '暂无可用租户';
  $('#btn-portal-code').disabled = !tenant;
  const content = $('#portal-content');
  if (!tenant) {
    content.innerHTML = `
      <section class="panel empty">
        <h2 class="empty__title">暂无可用租户</h2>
        ${isPlatform
          ? '<p class="empty__desc">请前往平台控制台，在「租户与账号池」中创建租户。</p><a class="btn btn--primary" href="../">前往平台控制台</a>'
          : '<p class="empty__desc">请联系平台管理员确认租户状态。</p>'}
      </section>`;
    return;
  }
  const snap = state.context;
  const grantByDev = new Map(snap.grants.map((g) => [g.deviceId, g]));
  const online = snap.devices.filter((d) => d.status === 'active' && d.online).length;

  content.innerHTML = `
    <section class="quota-cards">
      <div class="quota-card">
        <div class="quota-card__top">
          <span class="quota-card__label">已绑定活跃设备</span>
          <span class="quota-card__num">${tenant.activeDevices} / ${tenant.maxDevices}</span>
        </div>
        <progress class="meter meter--brand" max="100" value="${pct(tenant.activeDevices, tenant.maxDevices)}"></progress>
        <span class="field__hint">当前在线 ${online} 台</span>
      </div>
      <div class="quota-card">
        <div class="quota-card__top">
          <span class="quota-card__label">模式 A · 共享并发配额</span>
          <span class="quota-card__num">${tenant.activeShared} / ${tenant.maxSharedGrants}</span>
        </div>
        <progress class="meter meter--brand" max="100" value="${pct(tenant.activeShared, tenant.maxSharedGrants)}"></progress>
        <span class="field__hint">服务端集中续签并推送 AT</span>
      </div>
      <div class="quota-card">
        <div class="quota-card__top">
          <span class="quota-card__label">模式 B · 独占租约配额</span>
          <span class="quota-card__num">${tenant.activeLeases} / ${tenant.maxLeases}</span>
        </div>
        <progress class="meter meter--success" max="100" value="${pct(tenant.activeLeases, tenant.maxLeases)}"></progress>
        <span class="field__hint">单台设备原生运行并自动回传备份</span>
      </div>
    </section>

    <section class="panel">
      <div class="panel__head">
        <div>
          <h2 class="panel__title">可用账号池资源</h2>
          <p class="panel__sub">仅展示本租户获准使用的账号及其实时 5h / 7d 额度状态</p>
        </div>
        <button type="button" class="btn btn--primary btn--sm" data-p-action="grant">分配授权给设备</button>
      </div>
      ${snap.accounts.length === 0
        ? `<div class="empty"><div class="empty__title">暂无可用账号资源</div><div class="empty__desc">请联系平台管理员为本租户关联账号池。</div></div>`
        : `<div class="portal-account-grid">
            ${snap.accounts.map((a) => {
              const mm = accountModeMeta(a.mode);
              const canAssign = a.refreshOwner === 'server' && ((a.mode === 'idle') || (a.mode === 'shared' && a.activeGrants < a.maxShared));
              return `<div class="acc-tile">
                <div class="acc-tile__head">
                  <div>
                    <div class="cell-main">${esc(a.label)}</div>
                    <div class="cell-sub">${esc(a.planType || 'ChatGPT')} · 共享 ${a.activeGrants}/${a.maxShared}</div>
                  </div>
                  <span class="badge ${mm.cls}">${esc(mm.label)}</span>
                </div>
                ${renderQuotaMini(a.quota)}
                <div class="acc-tile__foot">
                  <span class="muted">AT ${a.atExpiresAt ? esc(fmtRemaining(a.atExpiresAt)) : '正常'}</span>
                  <button type="button" class="btn btn--sm" data-p-assign="${esc(a.id)}" ${canAssign ? '' : 'disabled'}>分配</button>
                </div>
              </div>`;
            }).join('')}
          </div>`}
    </section>

    <section class="panel">
      <div class="panel__head">
        <div>
          <h2 class="panel__title">活跃授权与租约</h2>
          <p class="panel__sub">查看每台设备当前使用的账号、模式与剩余时长，可随时收回或发起归还</p>
        </div>
      </div>
      ${snap.grants.length === 0
        ? `<div class="empty"><div class="empty__title">暂无生效中的授权</div><div class="empty__desc">点击上方「分配授权给设备」，Client Agent 会自动同步到本地 ~/.codex/auth.json。</div></div>`
        : `<div class="table-wrap"><table>
            <thead><tr><th>设备</th><th>账号</th><th>模式与状态</th><th>剩余时长</th><th class="actions-heading">操作</th></tr></thead>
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
                  <span class="badge ${grantKindMeta(g.kind).cls}">${grantKindMeta(g.kind).label}</span>
                  <span class="badge ${grantStatusMeta(g.status).cls}">${esc(grantStatusMeta(g.status).label)}</span>
                </td>
                <td class="num">${esc(fmtRemaining(g.endsAt))}</td>
                <td>
                  <div class="row-actions">
                    ${g.kind === 'share' ? `<button type="button" class="btn btn--sm" data-p-rotate="${esc(g.id)}">换号</button>` : ''}
                    <button type="button" class="btn btn--ghost-danger btn--sm" data-p-release="${esc(g.id)}">${g.kind === 'lease' ? '发起归还' : '收回'}</button>
                  </div>
                </td>
              </tr>`).join('')}
            </tbody>
          </table></div>`}
    </section>

    <section class="panel">
      <div class="panel__head">
        <div>
          <h2 class="panel__title">我的设备</h2>
          <p class="panel__sub">查看通过 accts-agent 注册的客户端电脑、在线状态与检测到的 Codex/桌面端版本</p>
        </div>
        <button type="button" class="btn btn--sm" data-p-action="enroll">生成新设备注册码</button>
      </div>
      ${snap.devices.length === 0
        ? `<div class="empty"><div class="empty__title">尚未绑定任何设备</div><div class="empty__desc">点击「绑定新设备」获取一次性注册码与一键执行命令。</div><button type="button" class="btn btn--primary" data-p-action="enroll">立即绑定设备</button></div>`
        : `<div class="table-wrap"><table>
            <thead><tr><th>设备名称</th><th>状态</th><th>客户端环境</th><th>当前授权</th><th class="actions-heading">操作</th></tr></thead>
            <tbody>
              ${snap.devices.map((d) => {
                const g = grantByDev.get(d.id);
                const ai = d.appInfo || {};
                const envStr = [ai.desktopAppName && `${ai.desktopAppName} ${ai.desktopAppVersion || ''}`.trim(), ai.codexCliVersion && `CLI ${ai.codexCliVersion}`].filter(Boolean).join(' · ');
                const dotCls = d.status === 'revoked' ? 'dot--revoked' : d.online ? 'dot--online' : 'dot--offline';
                return `<tr>
                  <td><div class="cell-main">${esc(d.name)}</div><div class="cell-sub">${esc(d.os || '?')}/${esc(d.arch || '?')} ${d.hostname ? `· ${esc(d.hostname)}` : ''}</div></td>
                  <td><span class="dot ${dotCls}"></span> ${d.status === 'revoked' ? '已吊销' : d.online ? '在线' : `离线 (${fmtRelative(d.lastSeenAt)})`}</td>
                  <td>${envStr ? esc(envStr) : '<span class="muted">等待上报</span>'}</td>
                  <td>${g ? esc(g.accountLabel) : '<span class="muted">空闲</span>'}</td>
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

    <section class="panel">
      <div class="panel__head">
        <div>
          <h2 class="panel__title">最近操作记录</h2>
        </div>
      </div>
      ${snap.auditLogs.length === 0
        ? `<div class="empty"><div class="empty__title">暂无记录</div></div>`
        : `<div class="table-wrap"><table>
            <thead><tr><th>时间</th><th>动作</th><th>详情</th></tr></thead>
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
}

function openEnrollModal() {
  const snap = state.context;
  if (!snap) {
    toast('当前没有可用的租户', 'error');
    return;
  }
  const tenantId = snap.tenant.id;
  openModal(
    `绑定新设备 · ${snap.tenant.name}`,
    `
      <div class="form-stack">
        <div class="field">
          <label class="field__label" for="pe-name">设备名称</label>
          <input id="pe-name" class="input" value="我的开发机" placeholder="例如 MacBook Pro">
        </div>
        <div><button type="button" class="btn btn--primary" id="pe-gen">生成一次性注册码</button></div>
        <div id="pe-out" hidden class="form-stack"></div>
        <div id="pe-err" class="form-error" hidden></div>
      </div>
    `,
    `<button type="button" class="btn" id="pe-close">关闭</button>`
  );
  $('#pe-close').addEventListener('click', closeModal);
  $('#pe-gen').addEventListener('click', async (ev) => {
    const errEl = $('#pe-err');
    errEl.hidden = true;
    const btn = ev.currentTarget;
    const name = $('#pe-name').value.trim() || '我的开发机';
    setBusy(btn, true, '生成中…');
    try {
      const res = await api.createCode({ tenantId, label: name });
      if (!btn.isConnected) return;
      renderEnrollment($('#pe-out'), snap.agentEndpoint, res, name, toast);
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
  const busy = new Set(snap.grants.map((g) => g.deviceId));
  const freeDevices = snap.devices.filter((d) => d.status === 'active' && !busy.has(d.id));
  let kind = 'share';
  let minutes = 1440;

  function draw(accountId = preselectAccountId, deviceId = '') {
    const eligible = snap.accounts.filter((a) => {
      if (a.refreshOwner !== 'server') return false;
      if (kind === 'share') return (a.mode === 'idle' || a.mode === 'shared') && a.activeGrants < a.maxShared;
      return a.mode === 'idle' && a.hasRefreshToken;
    });
    openModal(
      `分配授权给设备 · ${snap.tenant.name}`,
      `
        <form id="pg-form" class="form-stack">
          <div class="field">
            <span class="field__label">模式选择</span>
            <div class="segmented" id="pg-kind">
              <button type="button" class="segmented__item ${kind === 'share' ? 'is-active' : ''}" data-k="share">A · 共享 AT</button>
              <button type="button" class="segmented__item ${kind === 'lease' ? 'is-active' : ''}" data-k="lease">B · 独占租约</button>
            </div>
          </div>
          <div class="field">
            <label class="field__label" for="pg-acc">可用账号</label>
            <select id="pg-acc" class="select" required>
              ${accountId && eligible.length && !eligible.some((a) => a.id === accountId)
                ? '<option value="">原账号不适用于此模式，请重新选择</option>' : ''}
              ${eligible.length === 0
                ? '<option value="">当前无满足条件的账号</option>'
                : eligible.map((a) => `<option value="${esc(a.id)}" ${a.id === accountId ? 'selected' : ''}>${esc(a.label)} (${esc(accountModeMeta(a.mode).label)})</option>`).join('')}
            </select>
          </div>
          <div class="field">
            <label class="field__label" for="pg-dev">目标空闲设备</label>
            <select id="pg-dev" class="select" required>
              ${freeDevices.length === 0
                ? '<option value="">暂无空闲设备（请先绑定新设备或释放旧授权）</option>'
                : freeDevices.map((d) => `<option value="${esc(d.id)}" ${d.id === deviceId ? 'selected' : ''}>${esc(d.name)} ${d.online ? '(在线)' : '(离线)'}</option>`).join('')}
            </select>
          </div>
          <div class="field">
            <label class="field__label" for="pg-min">有效时长（分钟）</label>
            <input id="pg-min" class="input num" type="number" min="1" max="43200" value="${minutes}">
          </div>
          <div id="pg-err" class="form-error" hidden></div>
        </form>
      `,
      `<button type="button" class="btn" id="pg-cancel">取消</button>
       <button type="submit" form="pg-form" class="btn btn--primary" id="pg-submit" ${eligible.length && freeDevices.length ? '' : 'disabled'}>确认分配</button>`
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
    if (act.dataset.pAction === 'enroll') openEnrollModal();
    if (act.dataset.pAction === 'grant') openGrantModal();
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
      toast('已切换至其他可用共享账号', 'success');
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
      isLease ? '发起独占租约归还' : '收回共享授权',
      `<p>${isLease ? '将通知目标设备回传最新凭据并清空本地托管文件，完成后租约配额自动释放。' : '将立即停止推送并清空目标设备上的托管凭据。'}</p><div id="pr-err" class="form-error" hidden></div>`,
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
        toast(isLease ? '已通知设备归还租约' : '共享授权已收回', 'success');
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
      '永久吊销设备',
      `<p>吊销后该设备的客户端证书永久失效，所有授权将被收回且无法恢复。</p><div id="pv-err" class="form-error" hidden></div>`,
      `<button type="button" class="btn" id="pv-cancel">取消</button>
       <button type="button" class="btn btn--danger" id="pv-ok">确认吊销</button>`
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
