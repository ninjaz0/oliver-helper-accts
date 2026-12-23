import { api } from '../api.js';
import { bindMethods, methodPicker } from './account-login.js';
import { esc, fmtDateTime, fmtRemaining, setBusy } from '../format.js';
import { exclusivePlan, exclusiveQuota, exclusiveDevices } from '../exclusive.js';
import { createCardLogins, openLogins } from './card-logins.js';
import { isUncertain, validTOTPSeed } from './flows.js';

const $ = (sel, root = document) => root.querySelector(sel);
const labels = {
  pending: ['待授权', 'neutral'], needs_relogin: ['需重新授权', 'danger'],
  renewing: ['正在续签', 'warn'],
  ready: ['可分配', 'success'], assigned: ['已分配', 'brand'], expired: ['已到期', 'neutral'],
  unverified: ['未登录过', 'neutral'], fault: ['登录异常', 'danger'],
};

export const exclusiveStatusLabel = status => labels[status]?.[0] || '待核对';

function parseLine(line) {
  const parts = line.replace(/\r?\n$/, '').split('----');
  if (parts.length !== 3 && parts.length !== 4 || parts.some((part) => /[\r\n]/.test(part))) return null;
  const [email, password, totpSecret, inboxUrl = ''] = parts;
  return { email: email.trim(), password, totpSecret, inboxUrl: inboxUrl.trim() };
}

function entryError(entry) {
  if (!entry) return '请填写一行，分隔符有歧义时请用分栏填写。';
  if (!/^[^@\s]+@[^@\s]+$/.test(entry.email) || !entry.password.trim()) return '请检查邮箱和密码。';
  if (!validTOTPSeed(entry.totpSecret)) return '请输入完整的 Base32 验证器密钥，不能使用当期验证码。';
  if (entry.inboxUrl && !/^https:\/\/\S+$/.test(entry.inboxUrl)) return '取信链接应该是 https:// 开头的完整地址。';
  return '';
}

export function intakePreview(line) {
  const entry = parseLine(line);
  return entryError(entry) || `${entry.email[0]}***@${entry.email.split('@')[1]} · 已填写密码和验证器密钥${entry.inboxUrl ? '，有取信链接' : ''}`;
}

export function eligibleUsers(snap) {
  return snap.tenants.filter((t) => t.userKind === 'exclusive' && t.status === 'active' &&
    !t.isAdmin && t.username && t.hasPassword);
}

function accountRow(a, users, devices, checking, now) {
  const [label, tone] = labels[a.status] || ['待核对', 'neutral'];
  const action = (name, title, cls = '') => `<button type="button" class="btn btn--sm ${cls}" data-exclusive="${name}" data-id="${esc(a.id)}">${title}</button>`;
  let actions = '';
  if (checking) {
    actions = '<button type="button" class="btn btn--sm" disabled>核验中…</button>';
  } else if (a.status === 'pending' || a.status === 'needs_relogin') {
    actions = action('authorize', a.status === 'pending' ? '继续授权' : '重新授权', 'btn--primary');
  } else if (a.status === 'fault') {
    actions = action('manage', '修改资料', 'btn--primary');
  } else if (a.status !== 'expired') {
    if (a.serverLogin || openLogins(a).length) actions = action('check', '刷新额度');
    if (a.canAssign) actions += action('assign', '分配', 'btn--primary');
  }
  if (a.status !== 'expired' && a.status !== 'fault' && !checking) actions += action('manage', '资料与登录');
  actions += `<button type="button" class="btn btn--sm btn--ghost-danger" data-acc-del="${esc(a.id)}">删除</button>`;
  const user = users.get(a.tenantId);
  const using = exclusiveDevices(a, devices).length;
  const own = openLogins(a), lost = own.filter((l) => l.state === 'broken').length;
  return `<tr data-account-row="${esc(a.id)}">
    <td><div class="cell-main cell-note">${esc(a.email)}</div><div class="cell-sub">${esc(exclusivePlan(a))}</div></td>
    <td><span class="badge badge--${tone}">${label}</span>
      ${a.status === 'ready' && !a.verifiedAt ? '<span class="badge badge--neutral">未登录过</span>' : ''}
      ${using ? `<span class="badge badge--success">${using} 台电脑使用</span>` : ''}
      ${own.length > lost ? `<div class="cell-sub">${own.length - lost} 台电脑上有登录</div>` : ''}
      ${lost ? `<div class="cell-error">${lost} 台电脑需重新登录</div>` : ''}
      ${a.loginNote ? `<div class="${a.status === 'fault' ? 'cell-error' : 'cell-sub'}">${esc(a.loginNote)}</div>` : ''}
      <div class="cell-sub">${a.tenantId ? esc(user?.name || user?.username || '已分配') : '尚未分配'}</div></td>
    <td><div class="exclusive-label">剩余额度</div>${exclusiveQuota(a, now)}</td>
    <td class="num">${a.endsAt ? `<div>${esc(fmtRemaining(a.endsAt, now))}</div>
      <div class="cell-sub">${esc(fmtDateTime(a.endsAt))} 到期</div>` : a.tenantId ? '<div>已暂停计时</div><div class="cell-sub">登录成功后继续</div>'
      : `<div>未开始计时</div><div class="cell-sub">交付后 ${a.serviceDays} 天</div>`}<div class="cell-sub">${esc(fmtDateTime(a.createdAt))} 添加</div></td>
    <td><div class="row-actions">${actions || '—'}</div></td></tr>`;
}

// total counts all cards when the list has been narrowed by a search or filter.
export function renderExclusiveAdmin(snap, checks = new Map(), total = (snap.exclusiveAccounts || []).length) {
  const cards = snap.exclusiveAccounts || [];
  const users = new Map(snap.tenants.map((t) => [t.id, t]));
  // Judge expiry and resets by the server clock, as the status badges do.
  const now = Date.parse(snap.serverTime) || Date.now();
  return `<section class="panel"><div class="panel__head">
    <h2 class="panel__title">独享账号 · ${cards.length === total ? total : `${cards.length} / ${total}`}</h2>
    <div class="toolbar__group"><span class="field__hint">每个账号仅分配给一人，有效期从交付时开始</span>
      ${snap.clientLogin ? `<button type="button" class="btn btn--sm" data-exclusive="settings">登录方式 · ${{ on: '用户电脑', test: '试用中' }[snap.clientLogin] || '服务器'}</button>` : ''}</div>
  </div>${cards.length ? `<div class="table-wrap"><table class="exclusive-table">
    <thead><tr><th>账号 / 套餐</th><th>状态 / 用户</th><th>剩余额度</th><th>服务有效期</th><th class="actions-heading">操作</th></tr></thead>
    <tbody>${cards.map((a) => accountRow(a, users, snap.devices, checks.has(a.id), now)).join('')}</tbody></table></div>` :
    total ? '<div class="empty"><div class="empty__title">没有匹配的独享账号</div></div>' :
    `<div class="empty"><div class="empty__title">还没有独享账号</div><div class="empty__desc">${snap.clientLogin === 'on' ? '录入资料并选好套餐，就能分配或在商店出售。用户第一次上号时自动登录。' : '录入资料后，前往授权页确认登录。授权成功即可分配或在商店出售。'}</div></div>`}</section>`;
}

const cancel = '<button type="button" class="btn" id="exclusive-cancel">取消</button>';
const errorBox = '<div class="form-error" role="alert" id="exclusive-error" hidden></div>';

export function createExclusiveAdmin({ workspace, snapshot, openModal, closeModal, toast, refreshState,
  openLogin, setModalLocked, showList, redraw }) {
  const checks = new Map();
  const logins = createCardLogins({ snapshot, openModal, closeModal, toast, refreshState, setModalLocked });
  function render(snap, total) {
    const slot = $('#exclusive-slot', workspace);
    if (slot) slot.innerHTML = renderExclusiveAdmin(snap, checks, total);
  }
  function reset() {
    for (const check of checks.values()) check.abort();
    checks.clear();
  }
  function showError(el, text) {
    el.textContent = text;
    el.hidden = false;
  }
  function add() {
    if (!window.isSecureContext || window.location.protocol !== 'https:') {
      toast('请通过 HTTPS 打开管理后台，再录入账号。', 'error');
      return;
    }
    if (!snapshot()?.accountLoginFlows) {
      toast('服务端尚未支持新版授权，请升级并刷新页面。', 'error');
      return;
    }
    // Cards whose owner signs in need no authorization before they are sold.
    const direct = !!snapshot().clientLogin && snapshot().clientLogin !== 'off';
    openModal('添加独享账号', `<form class="form-stack" id="exclusive-form" autocomplete="off">
      <div class="segmented" role="group" aria-label="资料录入方式">
        <button type="button" class="segmented__item is-active" aria-pressed="true" data-entry="line">单行粘贴</button>
        <button type="button" class="segmented__item" aria-pressed="false" data-entry="fields">分栏填写</button>
      </div>
      <div id="exclusive-fields"></div>
      <div class="field"><label class="field__label" for="exclusive-days">服务天数</label>
        <input type="number" class="input" id="exclusive-days" min="1" step="1" inputmode="numeric" required value="28">
        <div class="field__hint" id="exclusive-estimate"></div></div>
      ${direct ? `<div class="field"><span class="field__label">登录方式</span>
        <div class="segmented" role="group" aria-label="登录方式">
          <button type="button" class="segmented__item" data-signin="user">用户上号时自动登录</button>
          <button type="button" class="segmented__item" data-signin="server">我现在授权</button>
        </div></div>
      <div class="field" data-signin-part="user"><label class="field__label" for="exclusive-plan">套餐</label>
        <select class="select" id="exclusive-plan"><option value="">请选择</option><option value="plus">Plus</option><option value="pro">Pro</option></select>
        <div class="field__hint">${snapshot().clientLogin === 'test' ? '目前只有试用用户能领到这样的账号。' : ''}首次登录时核对。登录不了或套餐不符，会自动给用户换一个，每个订单换一次。</div></div>` : ''}
      <div data-signin-part="server">${methodPicker()}</div>
      <div class="banner banner--info"><div class="banner__body"><div>入库后不计时，交付给用户时开始计算。商店订单按商品的天数交付。<span data-signin-part="server">授权页需要你本人确认。授权完成后，服务天数不能再修改，请先核对。</span></div></div></div>
      <div class="field__hint" role="status" id="exclusive-saved" hidden></div>
      ${errorBox}</form>`, `${cancel}<button type="submit" form="exclusive-form" class="btn btn--primary" id="exclusive-submit">保存并生成授权链接</button>`);
    const form = $('#exclusive-form');
    const fields = $('#exclusive-fields', form);
    const days = $('#exclusive-days', form);
    const err = $('#exclusive-error', form);
    const submit = $('#exclusive-submit');
    const plan = $('#exclusive-plan', form);
    const saved = $('#exclusive-saved', form);
    let method, methodAction, byUser = direct;
    const showSignin = () => {
      submit.textContent = byUser ? '保存入库' : '保存并' + methodAction;
      for (const el of form.querySelectorAll('[data-signin-part]')) el.hidden = (el.dataset.signinPart === 'user') !== byUser;
      for (const el of form.querySelectorAll('[data-signin]')) {
        const chosen = (el.dataset.signin === 'user') === byUser;
        el.classList.toggle('is-active', chosen);
        el.setAttribute('aria-pressed', String(chosen));
        el.onclick = () => { byUser = el.dataset.signin === 'user'; showSignin(); };
      }
      if (plan) plan.required = byUser;
    };
    bindMethods(form, (next, action) => {
      method = next;
      methodAction = action;
      showSignin();
    });
    $('#exclusive-cancel').onclick = closeModal;
    const input = (name, label, type = 'password', placeholder = '', optional = false) => `<div class="field">
      <label class="field__label" for="exclusive-${name}">${label}</label>
      <input class="input" id="exclusive-${name}" type="${type}" placeholder="${placeholder}"
        autocomplete="${type === 'password' ? 'new-password' : 'off'}" spellcheck="false" autocapitalize="off" ${optional ? '' : 'required'}></div>`;
    const format = '账号----密码----2FA密钥，后面可以再加 ----取信链接';
    fields.innerHTML = `<div id="exclusive-single">
      ${input('line', '账号资料', 'password', '账号----密码----2FA密钥')}
      <div class="field__hint" id="exclusive-preview" aria-live="polite"></div></div>
      <div id="exclusive-split" class="form-stack" hidden>
        ${input('email', '账号邮箱', 'email')}${input('password', '账号密码')}${input('seed', '2FA 验证器密钥')}${input('inbox', '取信链接（可选）', 'password', 'https://…', true)}
      </div>`;
    const line = $('#exclusive-line', form);
    const split = $('#exclusive-split', form);
    const email = $('#exclusive-email', split);
    const password = $('#exclusive-password', split);
    const seed = $('#exclusive-seed', split);
    const inbox = $('#exclusive-inbox', split);
    const preview = $('#exclusive-preview', form);
    const updatePreview = () => { preview.textContent = line.value ? intakePreview(line.value) : format; };
    let edited, current;
    function selectMode(mode) {
      if (mode === current) return;
      current = mode;
      const single = mode === 'line';
      err.hidden = true;
      if (single && edited === 'fields') {
        line.value = [email.value, password.value, seed.value, inbox.value.trim()].filter((part, i) => i < 3 || part).join('----');
      } else if (!single && edited === 'line') {
        const parts = parseLine(line.value);
        email.value = parts?.email || '';
        password.value = parts?.password || '';
        seed.value = parts?.totpSecret || '';
        inbox.value = parts?.inboxUrl || '';
        if (!parts && line.value) showError(err, '原始行已保留，无法自动分栏，请逐项核对。');
      }
      edited = null;
      for (const tab of form.querySelectorAll('[data-entry]')) {
        const selected = mode === tab.dataset.entry;
        tab.classList.toggle('is-active', selected);
        tab.setAttribute('aria-pressed', String(selected));
      }
      $('#exclusive-single', form).hidden = !single;
      line.disabled = !single;
      split.hidden = single;
      for (const field of split.querySelectorAll('input')) field.disabled = single;
      updatePreview();
      (single ? line : email).focus();
    }
    form.oninput = () => { err.hidden = saved.hidden = true; };
    line.oninput = () => { edited = 'line'; updatePreview(); };
    split.oninput = () => { edited = 'fields'; };
    line.onpaste = (e) => {
      const raw = e.clipboardData?.getData('text/plain') || '';
      if (/[\r\n]/.test(raw.replace(/\r?\n$/, ''))) {
        e.preventDefault();
        showError(err, `已拦截多行内容，每次只能录入一行。${line.value ? '原有内容未改动。' : ''}`);
      }
    };
    form.querySelectorAll('[data-entry]').forEach((tab) => { tab.onclick = () => selectMode(tab.dataset.entry); });
    selectMode('line');
    days.oninput = () => {
      const n = days.valueAsNumber;
      const valid = Number.isInteger(n) && n > 0 && n <= 3650;
      days.setCustomValidity(valid ? '' : '请输入 1 至 3650 的整数天数');
      $('#exclusive-estimate').textContent = valid ? '手动分配时从分配开始计算' : '请输入 1 至 3650 的整数天数';
    };
    days.oninput();
    form.onsubmit = async (e) => {
      e.preventDefault();
      if (submit.disabled) return;
      err.hidden = true;
      const entry = line.disabled
        ? { email: email.value.trim(), password: password.value, totpSecret: seed.value, inboxUrl: inbox.value.trim() }
        : parseLine(line.value);
      const problem = entryError(entry);
      if (problem) { showError(err, problem); return; }
      const data = line.disabled ? entry : { line: line.value };
      const targetEmail = entry.email;
      const validDays = days.valueAsNumber;
      if (byUser) data.plan = plan.value;
      setBusy(submit, true, '正在保存…');
      setModalLocked(true);
      $('#exclusive-cancel').disabled = true;
      const enabled = form.querySelectorAll('input:enabled,select:enabled,button:enabled');
      enabled.forEach((el) => { el.disabled = true; });
      const unlock = () => {
        enabled.forEach((el) => { el.disabled = false; });
        $('#exclusive-cancel').disabled = false;
        setModalLocked(false);
        setBusy(submit, false);
      };
      try {
        const { id } = await api.addExclusive({ ...data, validDays });
        if (!id) throw new Error('未收到独享账号编号');
        if (byUser) {
          if (form.isConnected) {
            for (const el of [line, email, password, seed, inbox]) el.value = '';
            unlock();
            updatePreview();
            saved.textContent = `${targetEmail} 已入库。可以继续录入下一个。`;
            saved.hidden = false;
            $('#exclusive-cancel').textContent = '完成';
            $('#exclusive-cancel').onclick = () => { closeModal(); showList(); };
            (line.disabled ? email : line).focus();
          }
          await refreshState(true);
          return;
        }
        fields.replaceChildren();
        if (!form.isConnected) return;
        // The card exists from here on. Any later step returns to its list.
        setModalLocked(false);
        showList();
        openLogin({ card: { id, email: targetEmail, status: 'pending' }, startMethod: method });
      } catch (error) {
        if (form.isConnected) {
          const unsure = isUncertain(error);
          showError(err, unsure ? '保存结果待核对。请先在独享列表中查找该邮箱，确认不存在后再重新提交。' : error.message);
          unlock();
          if (unsure) {
            submit.textContent = '已核对未保存，重新提交';
            refreshState(true);
          }
        }
      }
    };
  }

  // A dashboard poll replaces table rows. Keep the pending request keyed by
  // account, and tie the next step to its dialog instead of the old row.
  async function check(id) {
    if (checks.has(id)) return;
    const controller = new AbortController();
    const email = snapshot().exclusiveAccounts?.find((item) => item.id === id)?.email || id;
    checks.set(id, controller);
    redraw();
    try {
      const a = await api.checkExclusive(id, { signal: controller.signal });
      if (controller.signal.aborted) return;
      await refreshState(false);
      if (controller.signal.aborted) return;
      const latest = snapshot()?.exclusiveAccounts?.find((item) => item.id === id);
      const reason = latest?.quotaError || a.quotaError;
      toast(`${email}：${reason || '已更新额度'}`, reason ? 'error' : 'success');
    } catch (err) {
      if (controller.signal.aborted) return;
      toast(`${email}：${err.message}`, 'error');
      if (err.status === 409 || err.status === 404) await refreshState(true);
    } finally {
      if (checks.get(id) === controller) {
        checks.delete(id);
        if (snapshot()) redraw();
      }
    }
  }

  function assign(a) {
    let users = eligibleUsers(snapshot());
    openModal('分配独享账号', `<form id="exclusive-assign" class="form-stack">
      <div class="cell-note"><strong>${esc(a.email)}</strong> · ${esc(exclusivePlan(a))}<div class="cell-sub">从分配时开始计算 ${a.serviceDays} 天</div></div>
      <div class="banner banner--warn" id="exclusive-queue" role="status" hidden><div class="banner__body"></div></div>
      <div class="field"><label class="field__label" for="exclusive-owner">门户用户</label>
        <select id="exclusive-owner" class="select" required></select>
        <div class="field__hint" id="exclusive-users-hint"></div></div>
      <div class="banner banner--danger"><div class="banner__body" id="exclusive-review"></div></div>
      <label class="checkbox-row"><input type="checkbox" id="exclusive-agree" required>
        <span>我已核对账号和用户，了解分配后无法撤回</span></label>
      ${errorBox}</form>`, `${cancel}<button type="submit" form="exclusive-assign" id="exclusive-confirm" class="btn btn--primary">确认分配</button>`,
    { accountId: a.id });
    const form = $('#exclusive-assign');
    const btn = $('#exclusive-confirm');
    const owner = $('#exclusive-owner', form);
    const agree = $('#exclusive-agree', form);
    const err = $('#exclusive-error', form);
    const cancelBtn = $('#exclusive-cancel');
    let submitting = false;
    cancelBtn.onclick = closeModal;
    // Paid orders wait for the same cards. Say so before one is given away.
    api.shopAdmin().then(({ overview }) => {
      const waiting = overview.waiting?.[a.planType] || 0;
      if (!waiting || !form.isConnected) return;
      const banner = $('#exclusive-queue', form);
      banner.firstElementChild.textContent = `当前有 ${waiting} 个 ${exclusivePlan(a)} 订单在排队。手动分配会占用这张卡，排队的用户要继续等待。`;
      banner.hidden = false;
    }).catch(() => {});
    function review() {
      const user = users.find((u) => u.id === owner.value);
      $('#exclusive-review', form).textContent = `${a.email} 将归属 ${user ? `${user.name}（${user.username}）` : '所选用户'}，服务 ${a.serviceDays} 天。` +
        '分配后归属不可撤回，到期也不能转交他人，重新授权不会更改服务期限。';
    }
    function fillUsers(selected = '') {
      owner.replaceChildren(new Option('选择用户', ''), ...users.map((u) => new Option(`${u.name} · ${u.username}`, u.id)));
      owner.value = users.some((u) => u.id === selected) ? selected : '';
      $('#exclusive-users-hint', form).textContent = users.length
        ? '只显示可登录、非管理员的个人独享用户。' : '先在用户管理新建「个人独享」用户。';
      agree.checked = false;
      review();
    }
    function sync() {
      setModalLocked(submitting);
      cancelBtn.disabled = owner.disabled = agree.disabled = submitting;
      setBusy(btn, submitting, '分配中…');
      if (!submitting) btn.disabled = !users.length;
    }
    fillUsers();
    sync();
    owner.onchange = () => { agree.checked = false; err.hidden = true; review(); };
    form.onsubmit = async (e) => {
      e.preventDefault();
      if (btn.disabled || submitting) return;
      submitting = true;
      err.hidden = true;
      sync();
      const chosen = owner.value;
      try {
        await api.assignExclusive(a.id, chosen);
        if (!form.isConnected) return;
        submitting = false;
        sync();
        closeModal();
        const user = users.find((u) => u.id === chosen);
        toast(`${a.email} 已分配给 ${user?.name || '该用户'}`, 'success');
        await refreshState(true);
      } catch (error) {
        if (!form.isConnected || error.status === 401) return;
        const { adopted } = await refreshState(true);
        if (!form.isConnected) return;
        submitting = false;
        const latest = adopted && snapshot()?.exclusiveAccounts?.find((item) => item.id === a.id);
        const recipient = latest?.tenantId && snapshot().tenants.find((t) => t.id === latest.tenantId);
        if (adopted && !latest?.canAssign) {
          sync();
          closeModal();
          if (latest?.tenantId === chosen) toast(`${a.email} 已分配给 ${recipient?.name || '该用户'}`, 'success');
          else toast(`${a.email}：${recipient ? `已归属 ${recipient.name}，未作更改` : error.message}`, 'error');
          return;
        }
        // The server has just confirmed that nobody owns this card.
        if (error.code === 'tenant_ineligible' && adopted) {
          users = eligibleUsers(snapshot()).filter((u) => u.id !== chosen);
          fillUsers();
          sync();
          showError(err, '所选用户当前不符合分配条件，请改选其他用户。');
          owner.focus();
          return;
        }
        sync();
        showError(err, !adopted && isUncertain(error) ? '分配结果待核对。请刷新列表，确认账号仍未分配后再重试。' : error.message);
      }
    };
  }

  workspace.addEventListener('click', (e) => {
    const btn = e.target.closest('[data-exclusive]');
    if (!btn || snapshot()?.role !== 'platform') return;
    const { exclusive: action, id } = btn.dataset;
    if (action === 'settings') { logins.settings(); return; }
    const a = snapshot().exclusiveAccounts?.find((card) => card.id === id);
    if (!a) return;
    if (action === 'authorize') openLogin({ card: a });
    if (action === 'check') check(id);
    if (action === 'manage') logins.manage(a);
    if (action === 'assign' && a.canAssign) assign(a);
  });
  return { add, render, reset };
}
