import { amountOf, costField, saleField, invalidMoney, recordAmount } from './finance-input.js';
import { api } from '../api.js';
import { bindMethods, methodPicker } from './account-login.js';
import { esc, setBusy } from '../format.js';
import { exclusivePlan } from '../exclusive.js';
import { parseLine } from './paste-line.js';
import { cleanNote, createCardLogins, daysError, daysField, enteredDays, fullDays, noteError, noteField, visibilityField } from './card-logins.js';
import { isUncertain, validTOTPSeed } from './flows.js';
import { bindSource, createAddresses, keepSource, lastSource, mailTrouble, proofSite, sourceError, sourceOptions, takesAddress } from './mail-sources.js';

const $ = (sel, root = document) => root.querySelector(sel);

function entryError(entry) {
  if (!entry) return '请填写一行，分隔符有歧义时请用分栏填写。';
  if (!/^[^@\s]+@[^@\s]+$/.test(entry.email) || !entry.password.trim()) return '请检查邮箱和密码。';
  if (!validTOTPSeed(entry.totpSecret)) return '请输入完整的 Base32 验证器密钥，不能使用当期验证码。';
  if (entry.inboxUrl && !/^https:\/\/\S+$/.test(entry.inboxUrl)) return '第 4 段应该是 https:// 开头的完整地址。';
  return '';
}

export function intakePreview(line) {
  const entry = parseLine(line);
  return entryError(entry) || `${entry.email[0]}***@${entry.email.split('@')[1]} · 已填写密码和验证器密钥${entry.inboxUrl ? '，有取信链接' : ''}`;
}

export function eligibleUsers(snap) {
  return snap.tenants.filter((t) => t.userKind === 'exclusive' && t.status === 'active' &&
    t.username && t.hasPassword);
}

const cancel = '<button type="button" class="btn" id="exclusive-cancel">取消</button>';
const errorBox = '<div class="form-error" role="alert" id="exclusive-error" hidden></div>';

const userOption = (u) => `${u.name}${u.isAdmin ? '（管理员）' : ''} · ${u.username}`;

export function createExclusiveAdmin({ workspace, snapshot, openModal, closeModal, toast, refreshState,
  openLogin, setModalLocked, showList, redraw }) {
  const checks = new Map();
  let session = new AbortController(); // of the administrator who is signed in
  const logins = createCardLogins({ snapshot, openModal, closeModal, toast, refreshState, setModalLocked, session: () => session.signal });
  const addresses = createAddresses();
  function reset() {
    addresses.forget();
    session.abort();
    session = new AbortController();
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
    const sites = snapshot().mailWebsites || [];
    openModal('添加独享账号', `<form class="form-stack" id="exclusive-form" autocomplete="off">
      <div class="segmented" role="group" aria-label="资料录入方式">
        <button type="button" class="segmented__item is-active" aria-pressed="true" data-entry="line">单行粘贴</button>
        <button type="button" class="segmented__item" aria-pressed="false" data-entry="fields">分栏填写</button>
      </div>
      <div id="exclusive-fields"></div>
      <div class="field"><label class="field__label" for="exclusive-source">取码渠道</label>
        <select class="select" id="exclusive-source">${sourceOptions(lastSource(sites), sites)}</select></div>
      <div class="field" id="exclusive-source-field"><label class="field__label" for="exclusive-inbox"></label>
        <input class="input" id="exclusive-inbox" type="password" placeholder="https://…" autocomplete="new-password" spellcheck="false" autocapitalize="off"></div>
      ${direct ? `<div class="field"><span class="field__label">登录方式</span>
        <div class="segmented" role="group" aria-label="登录方式">
          <button type="button" class="segmented__item" data-signin="user">用户上号时自动登录</button>
          <button type="button" class="segmented__item" data-signin="server">我现在授权</button>
        </div></div>
      <div class="fin-fields"><div class="field" data-signin-part="user"><label class="field__label" for="exclusive-plan">套餐</label>
        <select class="select" id="exclusive-plan"><option value="">请选择</option><option value="plus">Plus</option><option value="pro">Pro</option></select>
        ${snapshot().clientLogin === 'test' ? '<div class="field__hint">目前只有内测用户能领到这样的账号。</div>' : ''}</div>` : ''}
      ${direct ? '' : '<div class="fin-fields">'}${daysField('exclusive-days')}${costField()}</div>
      ${noteField('exclusive-note')}
      ${visibilityField('exclusive-hide')}
      <div data-signin-part="server">${methodPicker()}</div>
      <div class="field__hint" role="status" id="exclusive-saved" hidden></div>
      <div class="banner banner--warn" role="status" id="exclusive-unmatched" hidden><div class="banner__body"></div></div>
      ${errorBox}</form>`, `${cancel}<button type="submit" form="exclusive-form" class="btn btn--primary" id="exclusive-submit">保存并生成授权链接</button>`);
    const form = $('#exclusive-form');
    const fields = $('#exclusive-fields', form);
    const hide = $('#exclusive-hide', form);
    const visibilityKey = 'accts-hide-exclusive-info';
    try { hide.checked = localStorage.getItem(visibilityKey) === 'true'; } catch { /* storage disabled */ }
    const err = $('#exclusive-error', form);
    const submit = $('#exclusive-submit');
    const plan = $('#exclusive-plan', form);
    const days = $('#exclusive-days', form), note = $('#exclusive-note', form);
    const saved = $('#exclusive-saved', form), unmatched = $('#exclusive-unmatched', form);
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
        ${input('email', '账号邮箱', 'email')}${input('password', '账号密码')}${input('seed', '2FA 验证器密钥')}
      </div>`;
    const line = $('#exclusive-line', form);
    const split = $('#exclusive-split', form);
    const email = $('#exclusive-email', split);
    const password = $('#exclusive-password', split);
    const seed = $('#exclusive-seed', split);
    const inbox = $('#exclusive-inbox', form), source = $('#exclusive-source', form);
    const showSource = bindSource(source, $('#exclusive-source-field', form));
    let chosen = false; // by a person, and not by what was pasted
    const setSource = id => { source.value = id; showSource(); };
    source.onchange = () => {
      chosen = true;
      inbox.value = addresses.chosen(source.value, inbox.value);
    };
    const preview = $('#exclusive-preview', form);
    addresses.open();
    inbox.value = addresses.chosen(source.value, '');
    const takeAddress = () => {
      const address = parseLine(line.value)?.inboxUrl || '';
      if (!chosen) setSource(address ? 'link' : lastSource(sites));
      inbox.value = addresses.pasted(address, inbox.value, source.value);
    };
    const updatePreview = () => { preview.textContent = line.value ? intakePreview(line.value) : format; };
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
    form.oninput = () => { err.hidden = saved.hidden = true; };
    line.oninput = () => { edited = 'line'; takeAddress(); updatePreview(); };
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
    form.onsubmit = async (e) => {
      e.preventDefault();
      if (submit.disabled) return;
      err.hidden = true;
      const cost = $('input[name="cost"]', form), amount = amountOf(cost);
      if (Number.isNaN(amount)) { showError(err, invalidMoney); return; }
      const entry = line.disabled
        ? { email: email.value.trim(), password: password.value, totpSecret: seed.value }
        : parseLine(line.value);
      const address = takesAddress(source.value) ? inbox.value.trim() : '', validDays = enteredDays(days.value);
      const proof = proofSite(source.value, sites);
      const noKey = proof && entry && !entry.totpSecret.trim() ? `「${proof.name}」要用 2FA 密钥取码，请先填写密钥。` : '';
      const problem = noKey || entryError(entry && { ...entry, inboxUrl: '' }) || sourceError(source.value, address) || (validDays ? '' : daysError) || noteError(note.value);
      if (problem) { showError(err, problem); return; }
      const data = { email: entry.email, password: entry.password, totpSecret: entry.totpSecret, mailSource: source.value, ...(address && { inboxUrl: address }), validDays, ...(cleanNote(note.value) && { note: cleanNote(note.value) }) };
      const targetEmail = entry.email, { signal } = session;
      if (byUser) data.plan = plan.value;
      if (hide.checked) data.hideInfo = true;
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
        const { id } = await api.addExclusive(data);
        if (!id) throw new Error('未收到独享账号编号');
        if (amount != null) await recordAmount('cost', id, amount, toast);
        if (cost) cost.value = '';
        if (chosen) keepSource(source.value);
        try { localStorage.setItem(visibilityKey, String(hide.checked)); } catch { /* storage disabled */ }
        if (proof) mailTrouble(api.checkMailbox, id, targetEmail, proof.name, signal).then(text => {
          if (!text) return;
          if (!form.isConnected) { toast(text, 'error'); return; }
          const row = document.createElement('div');
          row.textContent = text;
          unmatched.firstElementChild.append(row);
          unmatched.hidden = false;
        });
        if (byUser) {
          if (form.isConnected) {
            for (const el of [line, email, password, seed, note]) el.value = '';
            inbox.value = addresses.saved(source.value, address);
            days.value = days.defaultValue;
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

  // From a person: choose the account first, then the same dialog as in the list.
  function assignTo(person) {
    const cards = (snapshot().exclusiveAccounts || []).filter((a) => a.canAssign && a.status !== 'expired');
    openModal('分配账号 · ' + person.name, cards.length ? `<ul class="login-list">${cards.map((a) => `<li class="login-row">
      <div><div class="cell-main">${esc(a.email)}</div><div class="cell-sub">${esc([exclusivePlan(a), `${a.serviceDays} 天`, a.note].filter(Boolean).join('，'))}</div></div>
      <button type="button" class="btn btn--sm" data-choose-card="${esc(a.id)}" aria-label="选择 ${esc(a.email)}">选择</button></li>`).join('')}</ul>`
      : '<div class="empty"><div class="empty__title">没有可分配的账号</div></div>',
    `${cancel}${cards.length ? '' : '<button type="button" class="btn btn--primary" id="exclusive-first">添加账号</button>'}`);
    $('#exclusive-cancel').onclick = closeModal;
    const first = $('#exclusive-first');
    if (first) first.onclick = add;
    for (const el of document.querySelectorAll('[data-choose-card]')) el.onclick = () => assign(cards.find((a) => a.id === el.dataset.chooseCard), person.id);
  }

  function assign(a, person = '') {
    let users = eligibleUsers(snapshot());
    openModal('分配独享账号', `<form id="exclusive-assign" class="form-stack">
      <div class="cell-note"><strong>${esc(a.email)}</strong> · ${esc(exclusivePlan(a))}<div class="cell-sub">从分配时开始计算 ${a.serviceDays} 天</div></div>
      <div class="banner banner--warn" id="exclusive-queue" role="status" hidden><div class="banner__body"></div></div>
      <div class="field"><label class="field__label" for="exclusive-owner">门户用户</label>
        <select id="exclusive-owner" class="select" required></select>
        <div class="field__hint" id="exclusive-users-hint"></div></div>
      ${saleField()}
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
    const sale = $('input[name="sale"]', form);
    let submitting = false;
    cancelBtn.onclick = closeModal;
    // Paid orders wait for the same cards. Say so before one is given away.
    // They never get one with fewer days than the shop sells.
    if (a.serviceDays >= fullDays) api.shopAdmin().then(({ overview }) => {
      const waiting = overview.waiting?.[a.planType] || 0;
      if (!waiting || !form.isConnected) return;
      const banner = $('#exclusive-queue', form);
      banner.firstElementChild.textContent = `当前有 ${waiting} 个 ${exclusivePlan(a)} 订单在排队。手动分配会占用这张卡，排队的用户要继续等待。`;
      banner.hidden = false;
    }).catch(() => {});
    function review() {
      const user = users.find((u) => u.id === owner.value);
      // What an administrator uses is not sold.
      if (sale) sale.disabled = sale.parentElement.hidden = !!user?.isAdmin;
      $('#exclusive-review', form).textContent = `${a.email} 将归属 ${user ? `${user.name}（${user.username}）` : '所选用户'}，服务 ${a.serviceDays} 天。` +
        '分配后归属不可撤回，重新授权不会更改服务期限。';
    }
    function fillUsers(selected = '') {
      owner.replaceChildren(new Option('选择用户', ''), ...users.map((u) => new Option(userOption(u), u.id)));
      owner.value = users.some((u) => u.id === selected) ? selected : '';
      $('#exclusive-users-hint', form).textContent = users.length
        ? '只显示可登录的个人独享用户。' : '先在用户管理新建「个人独享」用户。';
      agree.checked = false;
      review();
    }
    function sync() {
      setModalLocked(submitting);
      cancelBtn.disabled = owner.disabled = agree.disabled = submitting;
      setBusy(btn, submitting, '分配中…');
      if (!submitting) btn.disabled = !users.length;
    }
    fillUsers(person);
    sync();
    owner.onchange = () => { agree.checked = false; err.hidden = true; review(); };
    form.onsubmit = async (e) => {
      e.preventDefault();
      if (btn.disabled || submitting) return;
      const amount = sale?.disabled ? null : amountOf(sale);
      if (Number.isNaN(amount)) { showError(err, invalidMoney); return; }
      submitting = true;
      err.hidden = true;
      sync();
      const chosen = owner.value;
      try {
        await api.assignExclusive(a.id, chosen, a.serviceDays);
        if (amount != null) await recordAmount('sale', a.id, amount, toast);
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
        // What was agreed to on this page is out of date.
        if (error.code === 'days_changed') {
          sync();
          closeModal();
          toast(`${a.email}：${error.message}`, 'error');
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
    if (action === 'move' && a.canMove) openLogin({ card: a, move: true });
    if (action === 'check') check(id);
    if (action === 'manage') logins.manage(a);
    if (action === 'assign' && a.canAssign) assign(a);
  });
  return { add, assignTo, reset, checks };
}
