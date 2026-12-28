import { api, createLatestRequest } from '../api.js';
import { copyFrom, esc, fmtDateTime, labelled } from '../format.js';
import { menu, menuItem } from '../menu.js';
import { morph } from '../motion.js';
import { canEnroll, useKey, cancelled } from '../passkeys.js';
import { showSteps, signIn } from '../session.js';

const cancel = '<button type="button" class="btn" data-modal-cancel>取消</button>';
const submit = text => cancel + `<button type="submit" form="manager-form" class="btn btn--primary">${text}</button>`;
const input = (id, title, value = '', max = 64) => `<label class="field"><span class="field__label">${title}</span>
  <input class="input" id="${id}" required maxlength="${max}" autocomplete="off" value="${esc(value)}"></label>`;
const actionLabels = { suspend: '停用', restore: '恢复', revoke: '撤销管理员权限', reset: '重置登录方式', password: '重置密码' };

export function createAdministrators({ workspace, showInventory, openPasswordReset, useExisting, openModal, closeModal, dialogs, openConfirmDialog, toast, refreshState, signedIn, snap }) {
  let current, items = [], former = [];
  const read = createLatestRequest();
  const $ = selector => document.querySelector(selector);
  function close() { current = null; items = []; former = []; read.abort(); }
  async function show(state) {
    if (!state || current === state) return;
    current = state;
    const task = read.next('list');
    if (!workspace.children.length) workspace.innerHTML = '<div role="status" class="empty is-late">正在加载…</div>';
    try {
      const result = await api.administrators(task);
      if (!read.isCurrent(task)) return;
      items = result.items;
      former = result.former || [];
      const tools = state.selfTenantId ? '<div class="tools tools--end"><button class="link-btn" data-own-keys>我的通行密钥<svg class="icon"><use href="#i-chevron"></use></svg></button></div>' : '';
      const table = !items.length ? '<div class="empty">还没有管理员</div>' : labelled(`<div class="table-wrap"><table class="list-table manager-list">
        <thead><tr><th>名字</th><th>登录账号</th><th>名下账号</th><th>电脑</th><th>登录方式</th><th>最近登录</th><th>状态</th><th class="actions-heading"><span class="sr-only">操作</span></th></tr></thead>
        <tbody>${items.map(person => {
          const self = person.id === state.selfTenantId, active = person.status === 'active';
          const methods = [person.passkeys && '通行密钥', person.totp && '手机验证器'].filter(Boolean).join('、');
          const more = self ? '' : menu('manager-' + person.id, person.name + ' 的更多操作',
            ['password', 'reset', active ? 'suspend' : 'restore', 'revoke'].map(action =>
              menuItem(`data-manager-action="${action}" data-person="${esc(person.id)}"`, actionLabels[action], { danger: action === 'revoke' })).join(''));
          return `<tr data-key="${esc(person.id)}"><td><button type="button" class="person-name" data-manager-info="${esc(person.id)}">${esc(person.name)}${self ? '（我）' : ''}</button></td>
            <td>${esc(person.username)}</td><td class="num">${esc(person.accounts ?? 0)}</td><td class="num">${esc(person.devices ?? 0)}</td><td>${methods || '待设置'}</td><td>${fmtDateTime(person.lastLogin)}</td>
            <td>${active ? '正常' : '<span class="badge badge--danger">已停用</span>'}</td><td><div class="row-actions">${more}</div></td></tr>`;
        }).join('')}</tbody></table></div>`);
      morph(workspace, `<div>${tools}${table}</div>`);
    } catch (err) {
      if (read.isCurrent(task)) workspace.innerHTML = `<div class="empty">${esc(err.message)} <button class="btn" data-retry-people>重试</button></div>`;
    }
  }

  function temporary(person, result) {
    openModal('临时密码 · ' + person.name, `<div class="highlight-code"><div><div class="field__hint">只显示这一次，24 小时内有效</div>
      <div class="highlight-code__val" id="temp-password" data-sensitive>${esc(result.password)}</div></div>
      <button type="button" class="btn btn--sm" id="copy-temporary">复制</button></div>`,
      '<button class="btn btn--primary" data-modal-cancel>关闭</button>');
    $('#copy-temporary').onclick = e => copyFrom(e.currentTarget, result.password);
  }

  async function bootstrap() {
    const initial = snap();
    try {
      const result = await api.administrators();
      if (!current || initial.loginInstance !== snap()?.loginInstance || document.querySelector('dialog[open]')) return;
      former = result.former || [];
      const pending = result.items.filter(p => p.status === 'active' && !p.totp && !p.passkeys);
      if (!pending.length) { add(true); return; }
      const options = pending.map(p => `<option value="${esc(p.id)}">${esc(p.name)} · ${esc(p.username)}</option>`).join('');
      openModal('继续设置管理员', `<form id="manager-form" class="form-stack">
        <label class="field"><span class="field__label">账号</span><select class="select" id="resume-person">${options}</select></label>
        <p class="review-copy" id="resume-warning">继续后原临时密码失效。</p></form>`, submit('继续'));
      const select = $('#resume-person');
      const chosen = () => pending.find(p => p.id === select.value);
      select.onchange = () => { $('#resume-warning').hidden = !chosen().pending; };
      select.onchange();
      $('#manager-form').onsubmit = async e => {
        e.preventDefault();
        const person = chosen();
        if (!person.pending) {
          closeModal();
          await useExisting(person.username);
          return;
        }
        const result = await dialogs.runPending(() => api.changeAdministrator(person.id, 'resume'));
        if (result?.ok) await continueSetup(person, result.result);
      };
    } catch (err) { if (snap() === initial) toast(err.message, 'error'); }
  }
  async function continueSetup(person, result) {
    try {
      const login = await signIn({ username: person.username, password: result.password });
      signedIn(login, result.password);
    } catch { temporary(person, result); }
  }
  function add(first = false) {
    const people = snap().tenants.filter(t => !t.isAdmin && t.status === 'active' && t.hasPassword && t.username).concat(former);
    openModal(first ? '创建首位管理员' : '添加管理员', `<form class="form-stack" id="manager-form">
      ${people.length && (!first || former.length) ? `<div class="segmented segmented--fill">
        <label class="segmented__item"><input type="radio" name="source" value="new" checked><span>新建账号</span></label>
        <label class="segmented__item"><input type="radio" name="source" value="existing"><span>已有用户</span></label></div>
        <label class="field" hidden><span class="field__label">选择用户</span><select class="select" id="manager-existing" disabled required>
        <option value="">请选择</option>${people.map(t => `<option value="${esc(t.id)}">${esc(t.name)} · ${esc(t.username)}</option>`).join('')}</select></label>` : ''}
      ${input('manager-name', '名字')}${input('manager-user', '账号')}</form>`, submit(first ? '继续' : '添加'));
    const form = $('#manager-form'), existing = $('#manager-existing');
    form.onchange = () => {
      if (!existing) return;
      for (const radio of form.querySelectorAll('[name=source]')) radio.parentElement.classList.toggle('is-active', radio.checked);
      const choose = form.elements.source.value === 'existing';
      existing.closest('label').hidden = existing.disabled = !choose;
      for (const el of form.querySelectorAll('.input')) el.closest('label').hidden = el.disabled = choose;
    };
    form.onchange();
    form.onsubmit = async e => {
      e.preventDefault();
      const person = { name: $('#manager-name').value.trim(), username: $('#manager-user').value.trim() };
      const id = existing && !existing.disabled && existing.value;
      const result = await dialogs.runPending(() => id ? api.changeAdministrator(id, 'grant') : api.newAdministrator(person));
      if (!result?.ok) return;
      if (first && !id) { await continueSetup(person, result.result); return; }
      if (!id) temporary(person, result.result);
      await refreshState();
    };
  }

  function change(person, action) {
    if (action === 'password') return openPasswordReset({ ...person, isAdmin: true });
    const messages = {
      suspend: '此账号会退出所有网页，停用期间无法登录。',
      revoke: '撤销后会退出所有网页，名下有账号、电脑或余额的保留客户身份，否则停用。',
      reset: '此账号会退出所有网页，已绑定的验证器和通行密钥都会移除。',
    };
    openConfirmDialog({ title: actionLabels[action] + ' · ' + person.name, message: messages[action], confirmLabel: actionLabels[action],
      danger: action !== 'restore', onConfirm: () => api.changeAdministrator(person.id, action) });
  }

  function keyForm(key) {
    openModal(key ? '重命名通行密钥' : '添加通行密钥',
      `<form id="manager-form">${input('key-label', '名字', key?.label || '', 48)}</form>`, submit(key ? '保存' : '添加'));
    $('#manager-form').onsubmit = async e => {
      e.preventDefault();
      const label = $('#key-label').value.trim();
      if (!label) return dialogs.announce('请填写名字');
      const result = await dialogs.runPending(async () => {
        try { return key ? await api.editKey({ id: key.id, label }) : await useKey({ purpose: 'create', label }); }
        catch (err) { if (!cancelled(err)) throw err; return null; }
      }, { keepOpen: true });
      if (!result?.result) return;
      keys();
      refreshState();
    };
  }

  async function keys() {
    const task = openModal('我的通行密钥', '<div role="status" class="is-late">正在加载…</div>');
    if (!task) return;
    try {
      const [m, config] = await Promise.all([api.methods(task), api.consoleOptions(task)]);
      if (!dialogs.isCurrent(task)) return;
      const list = m.keys.map((k, i) => `<li class="login-row"><div><div class="cell-main">${esc(k.label)}</div>
        <div class="cell-sub">添加于 ${fmtDateTime(k.added)}</div><div class="cell-sub">上次使用　${k.used ? fmtDateTime(k.used) : '从未'}</div></div>
        <div class="row-actions"><button class="btn btn--sm" data-rename-key="${i}">改名</button>
          ${m.totp || m.keys.length > 1 ? `<button class="btn btn--sm" data-remove-key="${i}">删除</button>` : ''}</div></li>`).join('');
      openModal('我的通行密钥', list ? `<ul class="login-list">${list}</ul>` : '<div class="empty">还没有通行密钥</div>',
        (!m.totp ? '<button class="btn" id="add-phone">绑定手机验证器</button>' : '') +
        (m.keys.length < 10 && canEnroll() && config.origin === location.origin ? '<button class="btn btn--primary" id="add-passkey">添加通行密钥</button>' : ''));
      $('#add-passkey')?.addEventListener('click', () => keyForm());
      $('#add-phone')?.addEventListener('click', () => {
        openModal('绑定手机验证器', '<div id="phone-setup"></div>');
        showSteps($('#phone-setup'), 'totp', { authenticator: true, inDialog: true, leave: closeModal, done() { keys(); refreshState(); } });
      });
      for (const el of document.querySelectorAll('[data-rename-key]')) el.onclick = () => keyForm(m.keys[el.dataset.renameKey]);
      for (const el of document.querySelectorAll('[data-remove-key]')) el.onclick = () => {
        const key = m.keys[el.dataset.removeKey];
        openConfirmDialog({ title: '删除通行密钥 · ' + key.label, message: '删除后无法再用这个通行密钥登录。', confirmLabel: '删除',
          onConfirm: async () => { await api.editKey({ id: key.id, remove: true }); setTimeout(() => { if (current) keys(); }); } });
      };
    } catch (err) { if (dialogs.isCurrent(task)) { closeModal(); toast(err.message, 'error'); } }
  }

  workspace.addEventListener('click', e => {
    const info = e.target.closest('[data-manager-info]');
    if (info) {
      const person = items.find(t => t.id === info.dataset.managerInfo);
      if (person) showInventory(person);
      return;
    }
    if (e.target.closest('[data-own-keys]')) keys();
    if (e.target.closest('[data-retry-people]')) { current = null; show(snap()); }
    const btn = e.target.closest('[data-manager-action]');
    const person = btn && items.find(t => t.id === btn.dataset.person);
    if (person) change(person, btn.dataset.managerAction);
  });
  return { show, add, close, bootstrap };
}
