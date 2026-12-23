// Updates of the desktop client: which release the computers have to run, who
// gets it first, and how it went (docs/auto-update).
import { api, createLatestRequest } from '../api.js';
import { esc, fmtDateTime, setBusy } from '../format.js';

const STATUS = {
  current: ['已是要求的版本', 'success'], pending: ['等待更新', 'neutral'], failed: ['更新失败', 'warn'],
  undone: ['已恢复旧版', 'danger'], legacy: ['不能自动更新', 'warn'],
};
const ORDER = ['undone', 'failed', 'pending', 'legacy', 'current'];
const PLATFORM = { 'darwin-arm64': 'Mac', 'darwin-amd64': 'Mac', 'windows-amd64': 'Windows x64', 'windows-arm64': 'Windows ARM64' };

const releaseOf = (data, build) => data.releases.find((r) => r.build === build);
export const versionText = (data, build) => {
  if (!build) return '无';
  const r = releaseOf(data, build);
  return `${r?.version ? `v${r.version}` : ''}（构建 ${build}）`;
};

const SYSTEM = { darwin: 'Mac', windows: 'Windows' };

/** How the test release did on the systems that it is for. */
export function trialState(data, r) {
  const trials = (data.trials || []).filter((t) => r.platforms.some((p) => p.startsWith(t.os)));
  return {
    worked: trials.filter((t) => t.updated).map((t) => `${SYSTEM[t.os]} ${t.updated} 台已更新`),
    waiting: trials.filter((t) => !t.updated && t.computers).map((t) => SYSTEM[t.os]),
    absent: trials.filter((t) => !t.updated && !t.computers).map((t) => SYSTEM[t.os]),
  };
}

/** What can be done with a release now, and why not if nothing can. */
export function releaseActions(data, r) {
  const p = data.policy;
  if (r.problem) return { note: r.problem };
  if (r.build === p.all) return { note: '正式版' };
  if (r.build < p.all) return { note: '旧版本' };
  if (r.build === p.test) {
    const t = trialState(data, r);
    const note = ['测试版', ...t.worked, t.waiting.length ? `等待 ${t.waiting.join('、')} 更新成功` : '',
      t.absent.length ? `内测用户没有可用的 ${t.absent.join('、')} 电脑` : ''].filter(Boolean).join('，');
    return t.worked.length && !t.waiting.length ? { act: 'all', label: '转为正式版', note } : { note };
  }
  if (r.build < p.test) return { note: '旧版本' };
  return data.insiders ? { act: 'test', label: '推送测试版', note: r.build === p.held ? `已暂停：${p.heldWhy}` : '未推送' }
    : { note: '未推送，还没有内测用户' };
}

function releases(data) {
  if (!data.releases.length) return '<div class="empty"><div class="empty__title">还没有可推送的版本</div><div class="empty__desc">发布时签名并上传后会显示在这里。</div></div>';
  return `<div class="table-wrap"><table><thead><tr><th>版本</th><th>适用于</th><th>说明</th><th>状态</th><th class="actions-heading">操作</th></tr></thead><tbody>${data.releases.map((r) => {
    const a = releaseActions(data, r);
    return `<tr><td><div class="cell-main">${r.version ? `v${esc(r.version)}` : '—'}</div><div class="cell-sub">构建 ${r.build}${r.publishedAt ? ` · ${esc(fmtDateTime(r.publishedAt))}` : ''}</div></td>
      <td>${esc([...new Set(r.platforms.map((x) => PLATFORM[x] || x))].join('、') || '—')}</td><td>${esc(r.notes || '')}</td><td>${esc(a.note)}</td>
      <td><div class="row-actions">${a.act ? `<button type="button" class="btn btn--sm btn--primary" data-update-act="${a.act}" data-build="${r.build}">${a.label}</button>` : ''}</div></td></tr>`;
  }).join('')}</tbody></table></div>`;
}

export function deviceRows(data) {
  return [...data.devices].sort((a, b) => ORDER.indexOf(a.status) - ORDER.indexOf(b.status) || b.lastSeenAt - a.lastSeenAt);
}

function devices(data) {
  const rows = deviceRows(data);
  if (!rows.length) return '<div class="empty"><div class="empty__title">最近 30 天没有电脑在线</div></div>';
  return `<div class="table-wrap"><table><thead><tr><th>电脑</th><th>用户</th><th>当前版本</th><th>状态</th><th>最近在线</th></tr></thead><tbody>${rows.map((d) => {
    const [label, tone] = STATUS[d.status];
    const result = d.result && d.result !== 'updated' && d.status !== 'current' ? d.reason : '';
    return `<tr><td><div class="cell-main">${esc(d.deviceName)}</div><div class="cell-sub">${esc(PLATFORM[d.platform] || (d.os === 'darwin' ? 'Mac' : 'Windows'))}</div></td>
      <td>${esc(d.tenantName)}${d.insider ? ' <span class="badge badge--neutral">内测</span>' : ''}</td><td>${d.build ? esc(versionText(data, d.build)) : '0.6.0 或更早'}</td>
      <td><span class="badge badge--${tone}">${label}</span>${result ? `<div class="cell-sub">${esc(result)}</div>` : ''}</td>
      <td>${esc(fmtDateTime(new Date(d.lastSeenAt * 1000).toISOString()))}</td></tr>`;
  }).join('')}</tbody></table></div>`;
}

export function clientUpdatesHTML(data) {
  const p = data.policy, c = data.counts;
  const active = p.test > p.all ? p.test : p.all;
  const count = (k) => `<div class="kpi-card"><div class="kpi-card__label">${STATUS[k][0]}</div><div class="kpi-card__value num">${c[k] || 0}</div></div>`;
  return `<div class="exit-head"><button type="button" class="btn btn--sm" data-goto-tab="devices">返回设备</button></div>
    ${p.held ? `<div class="usage-note usage-note--warn" role="status"><svg class="icon"><use href="#i-alert"></use></svg><span>${esc(versionText(data, p.held))} 已暂停推送：${esc(p.heldWhy)}。已经更新的电脑不受影响。</span></div>` : ''}
    <section class="panel"><div class="panel__head"><h2 class="panel__title">推送</h2><div class="toolbar__group">
        <button type="button" class="btn btn--sm" data-goto-tab="tenants">内测用户 ${data.insiders || 0} 个</button>
        ${active && p.held !== active ? '<button type="button" class="btn btn--sm btn--ghost-danger" data-update-act="hold">暂停推送</button>' : ''}</div></div>
      <div class="panel__body"><p>正式版：<strong>${esc(versionText(data, p.all))}</strong>${p.test > p.all ? `，测试版：<strong>${esc(versionText(data, p.test))}</strong>` : ''}</p>
        <p class="field__hint">推送后客户端自动下载并重启更新，用户不能关闭。30 分钟没有更新成功会停止托管，直到更新完成。测试版只推给内测用户，在用户管理里勾选。Mac 和 Windows 都更新成功后，再把同一个版本转为正式版。</p></div>
      ${releases(data)}</section>
    <section class="kpi-grid">${ORDER.map(count).join('')}</section>
    <section class="panel"><div class="panel__head"><h2 class="panel__title">电脑</h2><span class="field__hint">最近 30 天在线</span></div>${devices(data)}</section>
    <section class="panel"><div class="panel__head"><h2 class="panel__title">旧版客户端</h2>
        <button type="button" class="btn btn--sm ${p.blockLegacy ? '' : 'btn--ghost-danger'}" data-update-act="legacy">${p.blockLegacy ? '恢复允许使用' : '停用旧版'}</button></div>
      <div class="panel__body"><p>${p.blockLegacy ? '0.6.0 及更早的版本已停用，不能开始托管。' : `0.6.0 及更早的版本不能自动更新，仍可使用。现有 ${c.legacy || 0} 台。`}</p>
        <p class="field__hint">停用后，这些用户要到门户下载新版手动安装。归还账号和退出登录不受影响。命令行 Agent 不受影响。</p></div></section>`;
}

const CONFIRM = {
  test: (data, r) => ({ title: '推送测试版', body: `${data.insiders} 个内测用户的电脑会自动更新到 v${r.version}（构建 ${r.build}）并重启客户端。`, ok: '推送' }),
  all: (data, r) => ({ title: '转为正式版', body: `所有用户的电脑会自动更新到 v${r.version}（构建 ${r.build}）并重启客户端，用户不能取消。`, ok: '转为正式版',
    absent: trialState(data, r).absent }),
  hold: () => ({ title: '暂停推送', body: '还没有更新的电脑可以继续使用原来的版本。已经更新的电脑不会退回。', ok: '暂停' }),
  legacy: (data) => (data.policy.blockLegacy
    ? { title: '恢复旧版客户端', body: '0.6.0 及更早的版本可以重新开始托管。', ok: '恢复' }
    : { title: '停用旧版客户端', body: `现有 ${data.counts.legacy || 0} 台旧版电脑会在几分钟内停止托管，用户需要手动安装新版。`, ok: '停用旧版' }),
};

export function createClientUpdates({ workspace, openModal, closeModal, setModalLocked, toast }) {
  const requests = createLatestRequest();
  const $ = (sel) => document.querySelector(sel);
  let data, timer;

  const root = () => workspace.querySelector('#client-updates');
  const draw = () => { if (root() && data) root().innerHTML = clientUpdatesHTML(data); };

  async function load(quiet) {
    const task = requests.next('client-updates');
    try {
      const got = await api.clientUpdates(task);
      if (!requests.isCurrent(task) || !root()) return;
      data = got;
      draw();
    } catch (error) {
      if (!requests.isCurrent(task) || !root() || quiet || error.status === 401) return;
      root().innerHTML = `<div class="panel empty" role="alert"><p>${esc(error.message)}</p><button type="button" class="btn btn--sm" data-update-act="reload">重试</button></div>`;
    }
  }

  function show() {
    if (root()) return;
    workspace.innerHTML = '<div id="client-updates" class="shop-admin"><div class="panel empty" role="status">载入中…</div></div>';
    root().onclick = click;
    load();
    clearInterval(timer);
    timer = setInterval(() => { if (!document.hidden) load(true); }, 15000);
  }

  function close() {
    clearInterval(timer);
    timer = undefined;
    data = undefined;
    requests.abort();
  }

  // Runs one change in a dialog that stays open until the server has answered.
  function dialog({ title, body, ok, danger }, run) {
    openModal(title, `<form class="form-stack" id="client-update-form">${body}<div class="form-error" role="alert" id="client-update-error" hidden></div></form>`,
      `<button type="button" class="btn" id="client-update-cancel">取消</button><button type="submit" form="client-update-form" class="btn ${danger ? 'btn--danger' : 'btn--primary'}" id="client-update-ok">${ok}</button>`);
    const form = $('#client-update-form'), save = $('#client-update-ok'), err = $('#client-update-error');
    $('#client-update-cancel').onclick = closeModal;
    form.onsubmit = async (e) => {
      e.preventDefault();
      if (save.disabled) return;
      setBusy(save, true, '处理中…');
      setModalLocked(true);
      err.hidden = true;
      try {
        const got = await run(form);
        setModalLocked(false);
        if (form.isConnected) closeModal();
        requests.abort();
        data = got;
        draw();
        toast('已保存', 'success');
      } catch (error) {
        setModalLocked(false);
        if (!form.isConnected) return;
        setBusy(save, false);
        err.textContent = error.message;
        err.hidden = false;
      }
    };
  }

  function click(e) {
    const btn = e.target.closest('[data-update-act]');
    if (!btn) return;
    const act = btn.dataset.updateAct;
    if (act === 'reload') { load(); return; }
    if (!data) return;
    const release = releaseOf(data, Number(btn.dataset.build));
    const text = CONFIRM[act](data, release);
    const run = { test: () => api.pushClientUpdate(release.build, 'test'), all: () => api.pushClientUpdate(release.build, 'all', !!text.absent.length),
      hold: () => api.holdClientUpdate(), legacy: () => api.blockLegacyClients(!data.policy.blockLegacy) }[act];
    const sure = text.absent?.length ? `<p>内测用户没有能自动更新的 ${text.absent.join('、')} 电脑，这个版本还没有在 ${text.absent.join('、')} 上更新过。</p>
      <label class="checkbox-row"><input type="checkbox" required><span>没有在 ${text.absent.join('、')} 上试过，仍然转为正式版</span></label>` : '';
    dialog({ ...text, body: `<p>${esc(text.body)}</p>${sure}`, danger: act === 'all' || act === 'legacy' && !data.policy.blockLegacy }, run);
  }

  return { show, close, reload: () => load(true) };
}
