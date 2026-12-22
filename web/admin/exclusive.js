import { api } from '../api.js';
import { bindMethods, methodPicker } from './account-login.js';
import { esc, fmtDateTime, fmtRemaining, setBusy } from '../format.js';
import { exclusivePlan, exclusiveQuota, exclusiveDevices } from '../exclusive.js';

const $ = (sel, root = document) => root.querySelector(sel);
const labels = {
  pending: ['待授权', 'neutral'], needs_relogin: ['需重新授权', 'danger'],
  quota_pending: ['额度待核验', 'warn'], recheck: ['分配前复核', 'neutral'],
  ready: ['可分配', 'success'], assigned: ['已分配', 'brand'], expired: ['已到期', 'neutral'],
};

function parseLine(line) {
  const parts = line.replace(/\r?\n$/, '').split('----');
  if (parts.length !== 3 || parts.some((part) => /[\r\n]/.test(part))) return null;
  const [email, password, totpSecret] = parts;
  return { email: email.trim(), password, totpSecret };
}

function entryError(entry) {
  if (!entry) return '请填写一行，分隔符有歧义时请用分栏填写。';
  if (!/^[^@\s]+@[^@\s]+$/.test(entry.email) || !entry.password.trim()) return '请检查邮箱和密码。';
  const seed = entry.totpSecret.trim().replaceAll(' ', '');
  if (!/^[A-Z2-7]{16,205}={0,6}$/i.test(seed)) return '请输入 Base32 验证器密钥，不能使用当期验证码。';
  return '';
}

export function intakePreview(line) {
  const entry = parseLine(line);
  return entryError(entry) || `${entry.email[0]}***@${entry.email.split('@')[1]} · 已填写密码和验证器密钥`;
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
  } else if (a.status !== 'expired') {
    actions = action('check', '核验额度');
    if (!a.tenantId && ['ready', 'recheck'].includes(a.status)) actions += action('assign', a.canAssign ? '分配' : '复核并分配', 'btn--primary');
  }
  if (a.status === 'pending' || a.canDiscard) actions += action('discard', '删除录入', 'btn--ghost-danger');
  const user = users.get(a.tenantId);
  const using = exclusiveDevices(a, devices).length;
  return `<tr data-account-row="${esc(a.id)}">
    <td><div class="cell-main cell-note">${esc(a.email)}</div><div class="cell-sub">${esc(exclusivePlan(a))}</div></td>
    <td><span class="badge badge--${tone}">${label}</span>
      ${using ? `<span class="badge badge--success">${using} 台电脑使用</span>` : ''}
      <div class="cell-sub">${a.tenantId ? esc(user?.name || user?.username || '已分配') : '尚未分配'}</div></td>
    <td><div class="exclusive-label">剩余额度</div>${exclusiveQuota(a, now)}</td>
    <td class="num"><div>${esc(fmtRemaining(a.endsAt, now))}</div>
      <div class="cell-sub">${esc(fmtDateTime(a.endsAt))} 到期</div><div class="cell-sub">${esc(fmtDateTime(a.createdAt))} 添加</div></td>
    <td><div class="row-actions">${actions || '—'}</div></td></tr>`;
}

export function renderExclusiveAdmin(snap, checks = new Map()) {
  const cards = snap.exclusiveAccounts || [];
  const users = new Map(snap.tenants.map((t) => [t.id, t]));
  // Judge expiry and resets by the server clock, as the status badges do.
  const now = Date.parse(snap.serverTime) || Date.now();
  return `<section class="panel"><div class="panel__head">
    <h2 class="panel__title">独享账号 · ${cards.length}</h2>
    <span class="field__hint">每个账号仅分配给一人，有效期从添加时开始</span>
  </div>${cards.length ? `<div class="table-wrap"><table class="exclusive-table">
    <thead><tr><th>账号 / 套餐</th><th>状态 / 用户</th><th>剩余额度</th><th>服务有效期</th><th class="actions-heading">操作</th></tr></thead>
    <tbody>${cards.map((a) => accountRow(a, users, snap.devices, checks.has(a.id), now)).join('')}</tbody></table></div>` :
    `<div class="empty"><div class="empty__title">还没有独享账号</div><div class="empty__desc">录入资料后，前往授权页确认登录。核验额度后即可分配。</div></div>`}</section>`;
}

const cancel = '<button type="button" class="btn" id="exclusive-cancel">取消</button>';
const errorBox = '<div class="form-error" role="alert" id="exclusive-error" hidden></div>';

export function createExclusiveAdmin({ workspace, snapshot, openModal, closeModal, toast, refreshState,
  openConfirmDialog, openLogin, setModalLocked }) {
  const checks = new Map();
  function render(snap) {
    const slot = $('#exclusive-slot', workspace);
    if (slot) slot.innerHTML = renderExclusiveAdmin(snap, checks);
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
    openModal('添加独享账号', `<form class="form-stack" id="exclusive-form" autocomplete="off">
      <div class="segmented" role="group" aria-label="资料录入方式">
        <button type="button" class="segmented__item is-active" aria-pressed="true" data-entry="line">单行粘贴</button>
        <button type="button" class="segmented__item" aria-pressed="false" data-entry="fields">分栏填写</button>
      </div>
      <div id="exclusive-fields"></div>
      <div class="field"><label class="field__label" for="exclusive-days">有效天数</label>
        <input type="number" class="input" id="exclusive-days" min="1" step="1" inputmode="numeric" required value="30">
        <div class="field__hint" id="exclusive-estimate"></div></div>
      ${methodPicker()}
      <div class="banner banner--info"><div class="banner__body">保存后按每 24 小时一天计时。授权页需要你本人确认，取消授权不会暂停计时。</div></div>
      ${errorBox}</form>`, `${cancel}<button type="submit" form="exclusive-form" class="btn btn--primary" id="exclusive-submit">保存并生成授权链接</button>`);
    const form = $('#exclusive-form');
    const fields = $('#exclusive-fields', form);
    const days = $('#exclusive-days', form);
    const err = $('#exclusive-error', form);
    const submit = $('#exclusive-submit');
    let method;
    bindMethods(form, (next, action) => {
      method = next;
      submit.textContent = '保存并' + action;
    });
    $('#exclusive-cancel').onclick = closeModal;
    const input = (name, label, type = 'password', placeholder = '') => `<div class="field">
      <label class="field__label" for="exclusive-${name}">${label}</label>
      <input class="input" id="exclusive-${name}" type="${type}" placeholder="${placeholder}"
        autocomplete="${type === 'password' ? 'new-password' : 'off'}" spellcheck="false" autocapitalize="off" required></div>`;
    fields.innerHTML = `<div id="exclusive-single">
      ${input('line', '账号资料', 'password', '账号----密码----2FA密钥')}
      <div class="field__hint" id="exclusive-preview" aria-live="polite"></div></div>
      <div id="exclusive-split" class="form-stack" hidden>
        ${input('email', '账号邮箱', 'email')}${input('password', '账号密码')}${input('seed', '2FA 验证器密钥')}
      </div>`;
    const line = $('#exclusive-line', form);
    const split = $('#exclusive-split', form);
    const email = $('#exclusive-email', split);
    const password = $('#exclusive-password', split);
    const seed = $('#exclusive-seed', split);
    const preview = $('#exclusive-preview', form);
    const updatePreview = () => { preview.textContent = line.value ? intakePreview(line.value) : '账号----密码----2FA密钥'; };
    let edited;
    function selectMode(mode) {
      const single = mode === 'line';
      err.hidden = true;
      if (single && edited === 'fields') {
        line.value = [email.value, password.value, seed.value].join('----');
      } else if (!single && edited === 'line') {
        const parts = parseLine(line.value);
        email.value = parts?.email || '';
        password.value = parts?.password || '';
        seed.value = parts?.totpSecret || '';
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
    form.oninput = () => { err.hidden = true; };
    line.oninput = () => { edited = 'line'; updatePreview(); };
    split.oninput = () => { edited = 'fields'; };
    line.onpaste = (e) => {
      const raw = e.clipboardData?.getData('text/plain') || '';
      if (/[\r\n]/.test(raw.replace(/\r?\n$/, ''))) {
        e.preventDefault();
        line.value = '';
        line.oninput();
        showError(err, '请只粘贴一行资料。');
      }
    };
    form.querySelectorAll('[data-entry]').forEach((tab) => { tab.onclick = () => selectMode(tab.dataset.entry); });
    selectMode('line');
    days.oninput = () => {
      const n = days.valueAsNumber;
      const date = new Date(Date.now() + n * 86400000);
      const valid = Number.isInteger(n) && n > 0 && date.getUTCFullYear() <= 9999;
      days.setCustomValidity(valid ? '' : '请输入有效的正整数天数，到期年份不能超过 9999');
      $('#exclusive-estimate').textContent = valid
        ? `预计 ${fmtDateTime(date)} 到期 · 本地时间` : '请输入有效的正整数天数';
    };
    days.oninput();
    form.onsubmit = async (e) => {
      e.preventDefault();
      if (submit.disabled) return;
      err.hidden = true;
      const entry = line.disabled
        ? { email: email.value.trim(), password: password.value, totpSecret: seed.value }
        : parseLine(line.value);
      const problem = entryError(entry);
      if (problem) { showError(err, problem); return; }
      const data = line.disabled ? entry : { line: line.value };
      const targetEmail = entry.email;
      const validDays = days.valueAsNumber;
      setBusy(submit, true, '正在保存…');
      setModalLocked(true);
      $('#exclusive-cancel').disabled = true;
      const enabled = form.querySelectorAll('input:enabled,button:enabled');
      enabled.forEach((el) => { el.disabled = true; });
      try {
        const { id } = await api.addExclusive({ ...data, validDays });
        if (!id) throw new Error('未收到独享账号编号');
        fields.replaceChildren();
        if (!form.isConnected) return;
        setModalLocked(false);
        openLogin({ card: { id, email: targetEmail, status: 'pending' }, startMethod: method });
      } catch (error) {
        if (form.isConnected) {
          if (!error.status || error.status >= 500 || error.status < 400) {
            fields.replaceChildren();
            showError(err, '保存结果未确认。请先返回列表核对，若已有记录请点「继续授权」。');
            $('#exclusive-cancel').disabled = false;
            $('#exclusive-cancel').textContent = '返回列表';
            $('#exclusive-cancel').onclick = closeModal;
            setModalLocked(false);
            refreshState(false);
            return;
          }
          showError(err, error.message);
          enabled.forEach((el) => { el.disabled = false; });
          $('#exclusive-cancel').disabled = false;
          setModalLocked(false);
          setBusy(submit, false);
        }
      }
    };
  }

  // A dashboard poll replaces table rows. Keep the pending request keyed by
  // account, and tie the next step to its dialog instead of the old row.
  async function check(id, assignNext) {
    if (checks.has(id)) return;
    const controller = new AbortController();
    checks.set(id, controller);
    let progress;
    if (assignNext) {
      openModal('复核并分配', '<div role="status" id="exclusive-checking">正在核验额度和可选用户…</div>',
        cancel, { onClose: () => controller.abort() });
      progress = $('#exclusive-checking');
      $('#exclusive-cancel').onclick = closeModal;
    }
    render(snapshot());
    try {
      const a = await api.checkExclusive(id, { signal: controller.signal });
      if (controller.signal.aborted) return;
      const previous = snapshot();
      await refreshState(false);
      if (controller.signal.aborted || (progress && !progress.isConnected)) return;
      const latest = snapshot()?.exclusiveAccounts?.find((item) => item.id === id);
      if (assignNext && latest?.canAssign && previous !== snapshot()) {
        assign(latest);
        return;
      }
      if (progress) closeModal();
      const reason = latest?.quotaError || a.quotaError || (assignNext && (latest?.tenantId || a.tenantId)
        ? '账号已有归属，请查看最新列表' : assignNext ? '当前无法分配，请刷新列表后重试' : '');
      toast(reason || '已更新额度', reason ? 'error' : 'success');
    } catch (err) {
      if (controller.signal.aborted) return;
      if (progress?.isConnected) closeModal();
      toast(err.message, 'error');
      if (err.status === 409 || err.status === 404) await refreshState(true);
    } finally {
      if (checks.get(id) === controller) {
        checks.delete(id);
        if (snapshot() && $('.exclusive-table', workspace)) render(snapshot());
      }
    }
  }

  function assign(a) {
    const users = eligibleUsers(snapshot());
    const zero = a.quota.some((w) => w.remaining === 0);
    openModal('分配独享账号', `<form id="exclusive-assign" class="form-stack">
      <div class="cell-note"><strong>${esc(a.email)}</strong> · ${esc(exclusivePlan(a))}<div class="cell-sub">${esc(fmtDateTime(a.endsAt))} 到期 · 不重新计时</div></div>
      <div><div class="field__label">剩余额度</div>${exclusiveQuota(a)}</div>
      ${zero ? '<div class="banner banner--info"><div class="banner__body">当前有额度已耗尽。仍可分配，重置前使用可能受限。</div></div>' : ''}
      <div class="field"><label class="field__label" for="exclusive-owner">门户用户</label>
        <select id="exclusive-owner" class="select" required>
          <option value="">选择用户</option>${users.map((u) => `<option value="${esc(u.id)}">${esc(u.name)} · ${esc(u.username)}</option>`).join('')}</select>
        <div class="field__hint">${users.length ? '只显示可登录、非管理员的个人独享用户。' : '先在用户管理新建「个人独享」用户。'}</div></div>
      ${errorBox}</form>`, `${cancel}<button type="submit" form="exclusive-assign" id="exclusive-confirm" class="btn btn--primary" ${users.length ? '' : 'disabled'}>${zero ? '仍然分配' : '确认分配'}</button>`);
    $('#exclusive-cancel').onclick = closeModal;
    const form = $('#exclusive-assign');
    const btn = $('#exclusive-confirm');
    const owner = $('#exclusive-owner', form);
    const cancelBtn = $('#exclusive-cancel');
    let needsCheck = false;
    const setSubmitting = (busy) => {
      setModalLocked(busy);
      cancelBtn.disabled = busy;
      owner.disabled = busy || needsCheck;
      setBusy(btn, busy, '分配中…');
    };
    form.onsubmit = async (e) => {
      e.preventDefault();
      if (btn.disabled) return;
      if (needsCheck) {
        check(a.id, true);
        return;
      }
      setSubmitting(true);
      try {
        await api.assignExclusive(a.id, owner.value, a.sampleId);
        if (!form.isConnected) return;
        setSubmitting(false);
        closeModal();
        toast('账号已分配给该用户', 'success');
        await refreshState(true);
      } catch (error) {
        if (!form.isConnected) return;
        if (error.status === 409 || error.status === 404) {
          needsCheck = true;
          await refreshState(false);
          if (!form.isConnected) return;
          const latest = snapshot()?.exclusiveAccounts?.find((item) => item.id === a.id);
          if (!latest || latest.tenantId || ['expired', 'needs_relogin'].includes(latest.status)) {
            setSubmitting(false);
            closeModal();
            toast(error.message, 'error');
            return;
          }
          owner.replaceChildren(new Option('重新核验后选择用户', ''));
        }
        setSubmitting(false);
        showError($('#exclusive-error', form), error.message);
        if (needsCheck) btn.textContent = '重新核验';
      }
    };
  }

  workspace.addEventListener('click', (e) => {
    const btn = e.target.closest('[data-exclusive]');
    if (!btn || snapshot()?.role !== 'platform') return;
    const { exclusive: action, id } = btn.dataset;
    const a = snapshot().exclusiveAccounts?.find((card) => card.id === id);
    if (!a) return;
    if (action === 'authorize') openLogin({ card: a });
    if (action === 'check') check(id, false);
    if (action === 'assign') {
      if (a.canAssign) assign(a);
      else check(id, true);
    }
    if (action === 'discard') openConfirmDialog({
      title: '删除未授权的录入记录', message: `将删除 ${a.email} 的录入资料。已授权的账号无法通过此操作移除。`,
      confirmLabel: '删除录入', lockPending: true, onConfirm: async () => { await api.discardExclusive(id); },
    });
  });
  return { add, render, reset };
}
