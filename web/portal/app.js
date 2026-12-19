import { api, APIError } from '../api.js';
import {
  esc,
  fmtDateTime,
  fmtRelative,
  fmtRemaining,
  accountModeMeta,
  grantKindMeta,
  grantStatusMeta,
  renderQuotaMini,
  buildAgentCommands,
  copyText,
  createToaster,
  setBusy,
} from '../format.js';

const $ = (sel, root = document) => root.querySelector(sel);
const toast = createToaster($('#toast-region'));

const state = {
  snap: null,
  pollTimer: null,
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
}
$('#pm-close').addEventListener('click', closeModal);
modal.addEventListener('click', (e) => {
  if (e.target === modal) closeModal();
});

function showView(v) {
  $('#portal-boot').hidden = v !== 'boot';
  $('#portal-login').hidden = v !== 'login';
  $('#portal-app').hidden = v !== 'app';
}

async function boot() {
  showView('boot');
  $('#portal-boot-err').hidden = true;
  try {
    state.snap = await api.state();
    enterPortal();
  } catch (err) {
    if (err instanceof APIError && err.status === 401) {
      showView('login');
      $('#portal-key').focus();
      return;
    }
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

$('#btn-portal-logout').addEventListener('click', async () => {
  stopPolling();
  await api.logout().catch(() => {});
  state.snap = null;
  showView('login');
  toast('已退出客户门户');
});

function enterPortal() {
  showView('app');
  render();
  stopPolling();
  state.pollTimer = setInterval(async () => {
    if (document.hidden || modal.open) return;
    await refresh(true);
  }, 8000);
}

function stopPolling() {
  if (state.pollTimer) {
    clearInterval(state.pollTimer);
    state.pollTimer = null;
  }
}

async function refresh(silent = false) {
  try {
    state.snap = await api.state();
    render();
  } catch (err) {
    if (err instanceof APIError && err.status === 401) {
      stopPolling();
      closeModal();
      showView('login');
      toast('会话已失效，请重新登录', 'error');
      return;
    }
    if (!silent) toast(err.message, 'error');
  }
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

function render() {
  const snap = state.snap;
  if (!snap) return;
  const tenant = snap.tenants[0] || null;
  const isPlatform = snap.role === 'platform';

  $('#btn-back-admin').hidden = !isPlatform;
  $('#portal-tenant-name').textContent = tenant ? `${tenant.name} · 客户门户` : 'Oliver ACCTS · 客户门户';
  $('#portal-tenant-meta').textContent = tenant
    ? `${tenant.planName} · ${tenant.expiresAt ? `有效期至 ${fmtDateTime(tenant.expiresAt)}` : '长期有效'}`
    : `平台预览视图 · 共 ${snap.tenants.length} 个租户`;

  const grantByDev = new Map(snap.grants.map((g) => [g.deviceId, g]));
  const content = $('#portal-content');

  const quotaSection = tenant
    ? `<section class="quota-cards">
         <div class="quota-card">
           <div class="quota-card__top">
             <span class="quota-card__label">已绑定活跃设备</span>
             <span class="quota-card__num">${tenant.activeDevices} / ${tenant.maxDevices}</span>
           </div>
           <div class="meter"><div class="meter__fill meter__fill--brand" style="width:${pct(tenant.activeDevices, tenant.maxDevices)}%"></div></div>
           <span class="field__hint">当前在线 ${snap.summary.onlineDevices} 台</span>
         </div>
         <div class="quota-card">
           <div class="quota-card__top">
             <span class="quota-card__label">模式 A · 共享并发配额</span>
             <span class="quota-card__num">${tenant.activeShared} / ${tenant.maxSharedGrants}</span>
           </div>
           <div class="meter"><div class="meter__fill meter__fill--brand" style="width:${pct(tenant.activeShared, tenant.maxSharedGrants)}%"></div></div>
           <span class="field__hint">服务端集中续签并推送 AT</span>
         </div>
         <div class="quota-card">
           <div class="quota-card__top">
             <span class="quota-card__label">模式 B · 独占租约配额</span>
             <span class="quota-card__num">${tenant.activeLeases} / ${tenant.maxLeases}</span>
           </div>
           <div class="meter"><div class="meter__fill meter__fill--success" style="width:${pct(tenant.activeLeases, tenant.maxLeases)}%"></div></div>
           <span class="field__hint">单台设备原生运行并自动回传备份</span>
         </div>
       </section>`
    : '';

  content.innerHTML = `
    ${quotaSection}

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
                  <span class="badge ${mm.cls}">${mm.label}</span>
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
            <thead><tr><th>设备</th><th>账号</th><th>模式与状态</th><th>剩余时长</th><th style="text-align:right">操作</th></tr></thead>
            <tbody>
              ${snap.grants.map((g) => `<tr>
                <td>
                  <div class="cell-main" style="display:flex;align-items:center;gap:6px">
                    <span class="dot ${g.deviceOnline ? 'dot--online' : 'dot--offline'}"></span>
                    <span>${esc(g.deviceName)}</span>
                  </div>
                </td>
                <td><div class="cell-main">${esc(g.accountLabel)}</div><div class="cell-sub">${esc(g.accountEmail)}</div></td>
                <td>
                  <span class="badge ${grantKindMeta(g.kind).cls}">${grantKindMeta(g.kind).label}</span>
                  <span class="badge ${grantStatusMeta(g.status).cls}">${grantStatusMeta(g.status).label}</span>
                </td>
                <td class="num">${esc(fmtRemaining(g.endsAt))}</td>
                <td>
                  <div class="row-actions">
                    ${g.kind === 'share' ? `<button type="button" class="btn btn--sm" data-p-rotate="${esc(g.id)}">换号</button>` : ''}
                    <button type="button" class="btn btn--ghost-danger btn--sm" data-p-release="${esc(g.id)}" data-p-kind="${esc(g.kind)}">${g.kind === 'lease' ? '发起归还' : '收回'}</button>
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
            <thead><tr><th>设备名称</th><th>状态</th><th>客户端环境</th><th>当前授权</th><th style="text-align:right">操作</th></tr></thead>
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
  const snap = state.snap;
  const tenantId = snap.tenantId || (snap.tenants[0] && snap.tenants[0].id) || '';
  if (!tenantId) {
    toast('当前没有可用的租户', 'error');
    return;
  }
  openModal(
    '绑定新设备（生成注册码）',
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
      const cmds = buildAgentCommands(snap.agentEndpoint, res.code, name);
      let osTab = 'unix';
      const out = $('#pe-out');
      out.hidden = false;
      const draw = () => {
        out.innerHTML = `
          <div class="highlight-code">
            <div>
              <div class="field__hint">一次性注册码（${esc(fmtRemaining(res.expiresAt))}失效）</div>
              <div class="highlight-code__val">${esc(res.code)}</div>
            </div>
            <button type="button" class="btn btn--sm" id="pe-copy-code">复制</button>
          </div>
          <div class="toolbar">
            <div class="segmented" id="pe-os">
              <button type="button" class="segmented__item ${osTab === 'unix' ? 'is-active' : ''}" data-os="unix">macOS / Linux</button>
              <button type="button" class="segmented__item ${osTab === 'windows' ? 'is-active' : ''}" data-os="windows">Windows</button>
            </div>
            <button type="button" class="btn btn--sm" id="pe-copy-cmd">复制命令</button>
          </div>
          <pre class="code-box">${esc(cmds[osTab])}</pre>
        `;
        $('#pe-copy-code').addEventListener('click', async () => {
          if (await copyText(res.code)) toast('注册码已复制', 'success');
        });
        $('#pe-copy-cmd').addEventListener('click', async () => {
          if (await copyText(cmds[osTab])) toast('命令已复制', 'success');
        });
        $('#pe-os').addEventListener('click', (oe) => {
          const b = oe.target.closest('[data-os]');
          if (!b) return;
          osTab = b.dataset.os;
          draw();
        });
      };
      draw();
    } catch (err) {
      errEl.textContent = err.message;
      errEl.hidden = false;
    } finally {
      setBusy(btn, false);
    }
  });
}

function openGrantModal(preselectAccountId = '') {
  const snap = state.snap;
  const busy = new Set(snap.grants.map((g) => g.deviceId));
  const freeDevices = snap.devices.filter((d) => d.status === 'active' && !busy.has(d.id));
  let kind = 'share';
  let minutes = 1440;

  function draw() {
    const eligible = snap.accounts.filter((a) => {
      if (a.refreshOwner !== 'server') return false;
      if (kind === 'share') return (a.mode === 'idle' || a.mode === 'shared') && a.activeGrants < a.maxShared;
      return a.mode === 'idle' && a.hasRefreshToken;
    });
    openModal(
      '分配授权给设备',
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
              ${eligible.length === 0
                ? '<option value="">当前无满足条件的账号</option>'
                : eligible.map((a) => `<option value="${esc(a.id)}" ${a.id === preselectAccountId ? 'selected' : ''}>${esc(a.label)} (${accountModeMeta(a.mode).label})</option>`).join('')}
            </select>
          </div>
          <div class="field">
            <label class="field__label" for="pg-dev">目标空闲设备</label>
            <select id="pg-dev" class="select" required>
              ${freeDevices.length === 0
                ? '<option value="">暂无空闲设备（请先绑定新设备或释放旧授权）</option>'
                : freeDevices.map((d) => `<option value="${esc(d.id)}">${esc(d.name)} ${d.online ? '(在线)' : '(离线)'}</option>`).join('')}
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
      if (!b) return;
      kind = b.dataset.k;
      draw();
    });
    $('#pg-form').addEventListener('submit', async (e) => {
      e.preventDefault();
      const errEl = $('#pg-err');
      errEl.hidden = true;
      const btn = $('#pg-submit');
      setBusy(btn, true, '处理中…');
      try {
        await api.createGrant({
          accountId: $('#pg-acc').value,
          deviceId: $('#pg-dev').value,
          kind,
          minutes: Number($('#pg-min').value) || 60,
        });
        toast('授权分配成功', 'success');
        closeModal();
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
  const act = e.target.closest('[data-p-action]');
  if (act) {
    if (act.dataset.pAction === 'enroll') openEnrollModal();
    if (act.dataset.pAction === 'grant') openGrantModal();
    return;
  }
  const assignBtn = e.target.closest('[data-p-assign]');
  if (assignBtn) {
    openGrantModal(assignBtn.dataset.pAssign);
    return;
  }
  const rotBtn = e.target.closest('[data-p-rotate]');
  if (rotBtn) {
    setBusy(rotBtn, true, '换号中');
    try {
      await api.rotateGrant(rotBtn.dataset.pRotate);
      toast('已切换至其他可用共享账号', 'success');
      await refresh(true);
    } catch (err) {
      toast(err.message, 'error');
    } finally {
      setBusy(rotBtn, false);
    }
    return;
  }
  const relBtn = e.target.closest('[data-p-release]');
  if (relBtn) {
    const gid = relBtn.dataset.pRelease;
    const isLease = relBtn.dataset.pKind === 'lease';
    openModal(
      isLease ? '发起独占租约归还' : '收回共享授权',
      `<p>${isLease ? '将通知目标设备回传最新凭据并清空本地托管文件，完成后租约配额自动释放。' : '将立即停止推送并清空目标设备上的托管凭据。'}</p><div id="pr-err" class="form-error" hidden style="margin-top:12px"></div>`,
      `<button type="button" class="btn" id="pr-cancel">取消</button>
       <button type="button" class="btn btn--danger" id="pr-ok">确认</button>`
    );
    $('#pr-cancel').addEventListener('click', closeModal);
    $('#pr-ok').addEventListener('click', async (ev) => {
      const btn = ev.currentTarget;
      setBusy(btn, true, '处理中…');
      try {
        await api.releaseGrant(gid, false);
        toast(isLease ? '已通知设备归还租约' : '共享授权已收回', 'success');
        closeModal();
        await refresh(true);
      } catch (err) {
        $('#pr-err').textContent = err.message;
        $('#pr-err').hidden = false;
      } finally {
        setBusy(btn, false);
      }
    });
    return;
  }
  const revBtn = e.target.closest('[data-p-revoke]');
  if (revBtn) {
    const did = revBtn.dataset.pRevoke;
    openModal(
      '永久吊销设备',
      `<p>吊销后该设备的客户端证书永久失效，所有授权将被收回且无法恢复。</p><div id="pv-err" class="form-error" hidden style="margin-top:12px"></div>`,
      `<button type="button" class="btn" id="pv-cancel">取消</button>
       <button type="button" class="btn btn--danger" id="pv-ok">确认吊销</button>`
    );
    $('#pv-cancel').addEventListener('click', closeModal);
    $('#pv-ok').addEventListener('click', async (ev) => {
      const btn = ev.currentTarget;
      setBusy(btn, true, '吊销中…');
      try {
        await api.revokeDevice(did, '客户自助门户吊销');
        toast('设备已吊销', 'success');
        closeModal();
        await refresh(true);
      } catch (err) {
        $('#pv-err').textContent = err.message;
        $('#pv-err').hidden = false;
      } finally {
        setBusy(btn, false);
      }
    });
  }
});

boot();
