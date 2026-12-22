import { api } from '../api.js';
import { copyText, esc, fmtDateTime, fmtRemaining, safeOAuthURL, setBusy } from '../format.js';
import { exclusivePlan, exclusiveQuota, exclusiveDevices } from '../exclusive.js';
import { cancelOutcome, deviceFlowText, isUncertain, startCountdown, validTOTPSeed } from './flows.js';

const $ = (sel, root = document) => root.querySelector(sel);
const labels = {
  pending: ['待授权', 'neutral'], needs_relogin: ['需重新授权', 'danger'],
  quota_pending: ['额度待核验', 'warn'], recheck: ['分配前复核', 'neutral'],
  ready: ['可分配', 'success'], assigned: ['已分配', 'brand'], expired: ['已到期', 'neutral'],
};

export const exclusiveStatusLabel = status => labels[status]?.[0] || '待核对';

function parseLine(line) {
  const parts = line.replace(/\r?\n$/, '').split('----');
  if (parts.length !== 3 || parts.some((part) => /[\r\n]/.test(part))) return null;
  const [email, password, totpSecret] = parts;
  return { email: email.trim(), password, totpSecret };
}

function entryError(entry) {
  if (!entry) return '请填写一行，分隔符有歧义时请用分栏填写。';
  if (!/^[^@\s]+@[^@\s]+$/.test(entry.email) || !entry.password.trim()) return '请检查邮箱和密码。';
  if (!validTOTPSeed(entry.totpSecret)) return '请输入完整的 Base32 验证器密钥，不能使用当期验证码。';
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
  return `<tr>
    <td><div class="cell-main cell-note">${esc(a.email)}</div><div class="cell-sub">${esc(exclusivePlan(a))}</div></td>
    <td><span class="badge badge--${tone}">${label}</span>
      ${using ? `<span class="badge badge--success">${using} 台电脑使用</span>` : ''}
      <div class="cell-sub">${a.tenantId ? esc(user?.name || user?.username || '已分配') : '尚未分配'}</div></td>
    <td><div class="exclusive-label">剩余额度</div>${exclusiveQuota(a, now)}</td>
    <td class="num"><div>${esc(fmtRemaining(a.endsAt, now))}</div>
      <div class="cell-sub">${esc(fmtDateTime(a.endsAt))} 到期</div><div class="cell-sub">${esc(fmtDateTime(a.createdAt))} 添加</div></td>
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
    <span class="field__hint">每个账号仅分配给一人，有效期从添加时开始</span>
  </div>${cards.length ? `<div class="table-wrap"><table class="exclusive-table">
    <thead><tr><th>账号 / 套餐</th><th>状态 / 用户</th><th>剩余额度</th><th>服务有效期</th><th class="actions-heading">操作</th></tr></thead>
    <tbody>${cards.map((a) => accountRow(a, users, snap.devices, checks.has(a.id), now)).join('')}</tbody></table></div>` :
    total ? '<div class="empty"><div class="empty__title">没有匹配的独享账号</div></div>' :
    `<div class="empty"><div class="empty__title">还没有独享账号</div><div class="empty__desc">录入资料后，前往授权页确认登录。核验额度后即可分配。</div></div>`}</section>`;
}

const cancel = '<button type="button" class="btn" id="exclusive-cancel">取消</button>';
const errorBox = '<div class="form-error" role="alert" id="exclusive-error" hidden></div>';

export function createExclusiveAdmin({ workspace, snapshot, openModal, closeModal, toast, refreshState,
  openConfirmDialog, pollDeviceFlow, cancelDeviceFlow, stopDeviceFlowPoll, setModalLocked, showList, focusCard, redraw, clock }) {
  const checks = new Map();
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
    openModal('添加独享账号', `<form class="form-stack" id="exclusive-form" autocomplete="off">
      <div class="segmented">
        <button type="button" class="segmented__item is-active" aria-pressed="true" data-entry="line">单行粘贴</button>
        <button type="button" class="segmented__item" aria-pressed="false" data-entry="fields">分栏填写</button>
      </div>
      <div id="exclusive-fields"></div>
      <div class="field"><label class="field__label" for="exclusive-days">有效天数</label>
        <input type="number" class="input" id="exclusive-days" min="1" step="1" inputmode="numeric" required value="30">
        <div class="field__hint" id="exclusive-estimate"></div></div>
      <div class="banner banner--info"><div class="banner__body">保存后按每 24 小时一天计时。授权页需要你本人确认，取消授权不会暂停计时。授权完成后，有效天数和账号资料都不能再修改，请先核对。</div></div>
      ${errorBox}</form>`, `${cancel}<button type="submit" form="exclusive-form" class="btn btn--primary" id="exclusive-submit">添加并授权</button>`);
    const form = $('#exclusive-form');
    const fields = $('#exclusive-fields', form);
    const days = $('#exclusive-days', form);
    const err = $('#exclusive-error', form);
    const submit = $('#exclusive-submit');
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
    let edited, current;
    function selectMode(mode) {
      if (mode === current) return;
      current = mode;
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
        showError(err, `已拦截多行内容，每次只能录入一行。${line.value ? '原有内容未改动。' : ''}`);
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
      const popup = prepareWindow();
      try {
        const { id } = await api.addExclusive({ ...data, validDays });
        fields.replaceChildren();
        if (!form.isConnected) { popup?.close(); return; }
        // The card exists from here on. Any later step returns to its list.
        setModalLocked(false);
        showList();
        refreshState(true);
        authorize(id, targetEmail, popup, true);
      } catch (error) {
        popup?.close();
        if (form.isConnected) {
          const unsure = isUncertain(error);
          showError(err, unsure ? '保存结果待核对。请先在独享列表中查找该邮箱，确认不存在后再重新提交。' : error.message);
          enabled.forEach((el) => { el.disabled = false; });
          $('#exclusive-cancel').disabled = false;
          setModalLocked(false);
          setBusy(submit, false);
          if (unsure) {
            submit.textContent = '已核对未保存，重新提交';
            refreshState(true);
          }
        }
      }
    };
  }

  // Open during the click, then navigate only after validating the provider URL.
  // If the browser blocks it, the dialog still offers an explicit verification link.
  function prepareWindow() {
    try {
      const popup = window.open('about:blank', '_blank');
      if (popup) popup.opener = null;
      return popup;
    } catch { return null; }
  }

  async function authorize(id, targetEmail, popup = prepareWindow(), saved = false) {
    let stopCountdown = () => {};
    openModal('确认账号授权', `<div class="form-stack">
      ${saved ? '<div class="banner banner--info"><div class="banner__body">录入资料已保存并开始计时。授权未完成也可稍后从列表继续。</div></div>' : ''}
      <div id="exclusive-flow" class="form-stack">正在获取设备码…</div>${errorBox}</div>`,
      '<button type="button" class="btn" id="exclusive-cancel">关闭</button>', {
        async onClose() {
          stopCountdown();
          const result = await refreshState(true);
          if (saved) focusCard(id);
          return result;
        },
      });
    const box = $('#exclusive-flow');
    const err = $('#exclusive-error');
    const closeBtn = $('#exclusive-cancel');
    closeBtn.onclick = closeModal;
    const ended = (text, message) => {
      if (!box.isConnected) return;
      stopCountdown();
      box.textContent = text;
      if (message) showError(err, message);
      setBusy(closeBtn, false);
      closeBtn.hidden = false;
      closeBtn.textContent = '返回列表';
      closeBtn.onclick = closeModal;
    };
    const failed = (message, unsure) => ended(unsure ? `${targetEmail} 的录入记录已保留，授权结果待核对。`
      : `${targetEmail} 的录入记录已保留，本次授权未完成。可从列表重新发起。`, message);
    try {
      const res = await api.authorizeExclusive(id);
      const url = safeOAuthURL(res.verificationUrl);
      if (!url || !box.isConnected) {
        popup?.close();
        cancelDeviceFlow(res.flowId);
        failed('验证地址不受信任');
        return;
      }
      box.innerHTML = `<div class="cell-note">请在授权页确认 <strong>${esc(targetEmail)}</strong>，并按提示输入下方设备码。</div>
        <div class="highlight-code highlight-code--wrap"><div><div class="field__hint">设备码 · 与两步验证码不同 · <span id="exclusive-deadline"></span></div>
        <div class="highlight-code__val highlight-code__val--code">${esc(res.userCode)}</div></div><button type="button" id="exclusive-copy" class="btn btn--sm">复制设备码</button></div>
        <div class="toolbar"><a class="btn btn--primary" target="_blank" rel="noopener noreferrer" href="${esc(url)}">打开授权页</a>
          <span class="field__hint" role="status" id="exclusive-progress">等待授权，完成后自动核验额度…</span></div>
        <div class="field__hint">取消后保留录入记录，请同时关闭授权页面。</div>`;
      const progress = $('#exclusive-progress');
      stopCountdown = startCountdown($('#exclusive-deadline'), res.expiresAt, clock);
      $('#exclusive-copy').onclick = async () => toast(await copyText(res.userCode) ? '设备码已复制' : '请手动复制设备码');
      closeBtn.textContent = '取消授权';
      // Keep polling until the server confirms. It may already be saving.
      closeBtn.onclick = async () => {
        setBusy(closeBtn, true, '取消中…');
        try {
          const outcome = cancelOutcome(await api.cancelDeviceLogin(res.flowId));
          if (!box.isConnected) return;
          if (outcome.cancelled) {
            stopDeviceFlowPoll(false);
            ended('服务端已确认取消授权，录入记录已保留。');
            return;
          }
          progress.textContent = outcome.message;
        } catch (error) {
          if (box.isConnected) progress.textContent = `未能确认是否已取消：${error.message}`;
        }
        setBusy(closeBtn, false);
      };
      try { if (popup && !popup.closed) popup.location.replace(url); } catch { /* explicit link above */ }
      pollDeviceFlow(res.flowId, box, failed, async () => {
        await closeModal();
        const card = snapshot()?.exclusiveAccounts?.find((a) => a.id === id);
        if (card?.canAssign) toast(`${targetEmail}：授权成功，额度已核验，可以分配`, 'success');
        else toast(`${targetEmail}：${card?.quotaError || '授权流程已完成，请查看账号状态'}`, card?.quotaError ? 'error' : 'success');
      }, (result) => {
        if (!box.isConnected) return;
        if (result.phase === 'completing') progress.textContent = deviceFlowText(result);
        closeBtn.hidden = result.canCancel === false;
      });
    } catch (error) {
      popup?.close();
      failed(error.message);
    }
  }

  // A dashboard poll replaces table rows. Keep the pending request keyed by
  // account, and tie the next step to its dialog instead of the old row.
  async function check(id, assignNext) {
    if (checks.has(id)) return;
    const controller = new AbortController();
    const email = snapshot().exclusiveAccounts?.find((item) => item.id === id)?.email || id;
    checks.set(id, controller);
    let progress;
    if (assignNext) {
      openModal('复核并分配', '<div role="status" id="exclusive-checking">正在核验额度和可选用户…</div>',
        cancel, { onClose: () => controller.abort() });
      progress = $('#exclusive-checking');
      $('#exclusive-cancel').onclick = closeModal;
    }
    redraw();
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
      toast(`${email}：${reason || '已更新额度'}`, reason ? 'error' : 'success');
    } catch (err) {
      if (controller.signal.aborted) return;
      if (progress?.isConnected) closeModal();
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
    let stopCountdown = () => {};
    let users = eligibleUsers(snapshot());
    const zero = a.quota.some((w) => w.remaining === 0);
    openModal('分配独享账号', `<form id="exclusive-assign" class="form-stack">
      <div class="cell-note"><strong>${esc(a.email)}</strong> · ${esc(exclusivePlan(a))}<div class="cell-sub">${esc(fmtDateTime(a.endsAt))} 到期 · 不重新计时</div></div>
      <div><div class="field__label">剩余额度</div>${exclusiveQuota(a)}
        <div class="field__hint">本次核验 <span id="exclusive-deadline"></span></div></div>
      ${zero ? '<div class="banner banner--info"><div class="banner__body">当前有额度已耗尽。仍可分配，重置前使用可能受限。</div></div>' : ''}
      <div class="field"><label class="field__label" for="exclusive-owner">门户用户</label>
        <select id="exclusive-owner" class="select" required></select>
        <div class="field__hint" id="exclusive-users-hint"></div></div>
      <div class="banner banner--danger"><div class="banner__body" id="exclusive-review"></div></div>
      <label class="checkbox-row"><input type="checkbox" id="exclusive-agree" required>
        <span>我已核对账号和用户，了解分配后无法撤回</span></label>
      ${errorBox}</form>`, `${cancel}<button type="submit" form="exclusive-assign" id="exclusive-confirm" class="btn btn--primary">${zero ? '仍然分配' : '确认分配'}</button>`,
    { onClose: () => stopCountdown() });
    const form = $('#exclusive-assign');
    const btn = $('#exclusive-confirm');
    const owner = $('#exclusive-owner', form);
    const agree = $('#exclusive-agree', form);
    const err = $('#exclusive-error', form);
    const cancelBtn = $('#exclusive-cancel');
    const confirmText = btn.textContent;
    let needsCheck = false;
    let submitting = false;
    cancelBtn.onclick = closeModal;
    function review() {
      const user = users.find((u) => u.id === owner.value);
      $('#exclusive-review', form).textContent = `${a.email} 将归属 ${user ? `${user.name}（${user.username}）` : '所选用户'}，服务至 ${fmtDateTime(a.endsAt)}。` +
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
      cancelBtn.disabled = submitting;
      owner.disabled = agree.disabled = submitting || needsCheck;
      setBusy(btn, submitting, '分配中…');
      if (!submitting) {
        btn.textContent = needsCheck ? '重新核验' : confirmText;
        btn.disabled = !needsCheck && !users.length;
      }
    }
    function requireCheck(message) {
      needsCheck = true;
      stopCountdown();
      $('#exclusive-deadline', form).textContent = '已失效';
      sync();
      showError(err, message);
    }
    // Every deadline comes from the server's sample, never from this dialog.
    function watchDeadline(card) {
      stopCountdown();
      stopCountdown = startCountdown($('#exclusive-deadline', form), card.confirmExpiresAt, clock, () => {
        if (!submitting && form.isConnected) requireCheck('额度核验已过期，请重新核验后再分配。');
      });
    }
    fillUsers();
    sync();
    watchDeadline(a);
    owner.onchange = () => { agree.checked = false; err.hidden = true; review(); };
    form.onsubmit = async (e) => {
      e.preventDefault();
      if (btn.disabled || submitting) return;
      if (needsCheck) {
        check(a.id, true);
        return;
      }
      submitting = true;
      err.hidden = true;
      sync();
      const chosen = owner.value;
      try {
        await api.assignExclusive(a.id, chosen, a.sampleId);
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
        if (adopted && (!latest || latest.tenantId || ['expired', 'needs_relogin'].includes(latest.status))) {
          sync();
          closeModal();
          if (latest?.tenantId === chosen) toast(`${a.email} 已分配给 ${recipient?.name || '该用户'}`, 'success');
          else toast(`${a.email}：${recipient ? `已归属 ${recipient.name}，未作更改` : error.message}`, 'error');
          return;
        }
        // Another user may take this card only while the same sample is still
        // valid and the server has just confirmed that nobody owns it.
        if (error.code === 'tenant_ineligible' && latest?.canAssign && latest.sampleId === a.sampleId) {
          users = eligibleUsers(snapshot()).filter((u) => u.id !== chosen);
          fillUsers();
          sync();
          showError(err, '所选用户当前不符合分配条件，请改选其他用户。本次额度核验仍有效。');
          owner.focus();
          return;
        }
        const unsure = !adopted && isUncertain(error);
        requireCheck(unsure ? '分配结果待核对，请重新核验。若账号已有归属，列表会显示最新用户。' : error.message);
      }
    };
  }

  workspace.addEventListener('click', (e) => {
    const btn = e.target.closest('[data-exclusive]');
    if (!btn || snapshot()?.role !== 'platform') return;
    const { exclusive: action, id } = btn.dataset;
    const a = snapshot().exclusiveAccounts?.find((card) => card.id === id);
    if (!a) return;
    if (action === 'authorize') authorize(id, a.email);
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
