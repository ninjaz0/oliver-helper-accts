// Exclusive cards that are signed in to on their owner's computer: who takes
// part, what the administrator entered, and the logins of the computers.
import { bindSource, mailTrouble, proofSite, sourceError, sourceOptions, takesAddress } from './mail-sources.js';
import { api } from '../api.js';
import { esc, fmtDateTime, setBusy, sure } from '../format.js';
import { exclusivePlan } from '../exclusive.js';
import { validTOTPSeed } from './flows.js';

const $ = (sel, root = document) => root.querySelector(sel);
const states = { active: ['已登录', 'success'], broken: ['需重新登录', 'warn'], ending: ['正在撤销', 'neutral'], ended: ['已结束', 'neutral'] };
const revoked = { accepted: '已撤销', failed: '撤销未成功', pending: '等待撤销' };

export const openLogins = (card) => (card.logins || []).filter((l) => l.state === 'active' || l.state === 'broken');

function loginRow(l, now) {
  const [label, tone] = states[l.state] || ['待核对', 'neutral'];
  const lapsed = l.state === 'active' && Date.parse(l.atExpiresAt) <= now;
  const facts = l.state === 'active' || l.state === 'broken'
    ? [`${fmtDateTime(l.createdAt)} 登录`, l.usedAt ? `最近使用 ${fmtDateTime(l.usedAt)}` : '', l.version > 1 ? `续签 ${l.version - 1} 次` : '',
      l.state === 'active' ? `${lapsed ? '已于' : '有效到'} ${fmtDateTime(l.atExpiresAt)}${lapsed ? ' 过期' : ''}` : '', l.unchecked ? '待核实' : '']
    : [`${fmtDateTime(l.endedAt || l.createdAt)} 结束`, l.endReason, revoked[l.revokeStatus]];
  const actions = l.state === 'active' || l.state === 'broken' ? `
    ${lapsed ? `<button type="button" class="btn btn--sm" data-login-act="renew" data-login="${esc(l.id)}">代为续签</button>` : ''}
    <button type="button" class="btn btn--sm btn--ghost-danger" data-login-act="revoke" data-login="${esc(l.id)}">撤销登录</button>` : '';
  return `<li class="login-row"><div><div class="cell-main">${esc(l.deviceName)} <span class="badge badge--${tone}">${label}</span></div>
    <div class="cell-sub">${esc(facts.filter(Boolean).join(' · '))}</div></div><div class="row-actions">${actions}</div></li>`;
}

export function loginList(card, now = Date.now()) {
  const list = card.logins || [];
  return list.length ? `<ul class="login-list">${list.map((l) => loginRow(l, now)).join('')}</ul>`
    : '<p class="field__hint">还没有电脑登录过这个账号。</p>';
}

export const fullDays = 28; // what the shop sells
/** The days that were entered, or 0 if they are not possible. */
export const enteredDays = (text) => (/^\d{1,2}$/.test(text.trim()) && Number(text) <= fullDays ? Number(text) : 0);
export const daysError = `有效天数请填 1 到 ${fullDays} 的整数。`;
export const daysField = (id, value = fullDays) => `<div class="field"><label class="field__label" for="${id}">有效天数</label>
  <input class="input num" id="${id}" inputmode="numeric" autocomplete="off" value="${esc(value)}"></div>`;

/** The note as the server keeps it, on one line. */
export const cleanNote = text => text.replace(/\r\n|[\p{Cc}\u2028\u2029]/gu, ' ').trim();
export const noteError = text => ([...cleanNote(text)].length > 64 ? '备注最多 64 个字。' : '');
export const noteField = (id, value = '') => `<div class="field"><label class="field__label" for="${id}">备注</label>
  <input class="input" id="${id}" autocomplete="off" value="${esc(value)}"></div>`;

export const visibilityField = (id, hidden = false) => `<label class="checkbox-row"><input type="checkbox" role="switch" id="${id}" ${hidden ? 'checked' : ''}><span>对用户隐藏账号信息</span></label>`;

// Empty if the website that it had is not there anymore.
const sourceOf = card => card.mailGone ? '' : card.mailSource || (card.hasInbox ? 'link' : 'manual');

/** What changed in the form, or why it cannot be saved. */
export function editPayload(card, values) {
  const body = {};
  if (values.hideInfo !== undefined && values.hideInfo !== !!card.hideInfo) body.hideInfo = values.hideInfo;
  if (card.status === 'expired') return 'hideInfo' in body ? { body } : { problem: '没有要保存的修改。' };
  if (values.password.trim()) body.password = values.password;
  if (values.seed.trim()) {
    if (!validTOTPSeed(values.seed)) return { problem: '请输入完整的 Base32 验证器密钥，不能使用当期验证码。' };
    body.totpSecret = values.seed;
  }
  const had = sourceOf(card), address = takesAddress(values.source) ? values.inbox.trim() : '';
  if (values.source !== had || address) {
    const problem = sourceError(values.source, address, values.source === had);
    if (problem) return { problem };
    body.mailSource = values.source;
    if (address) body.inboxUrl = address;
  }
  if (values.plan && values.plan !== card.planType) body.plan = values.plan;
  if (values.days !== undefined && values.days.trim() !== String(card.serviceDays)) {
    body.validDays = enteredDays(values.days);
    if (!body.validDays) return { problem: daysError };
  }
  if (values.note !== undefined && cleanNote(values.note) !== (card.note || '')) {
    body.note = cleanNote(values.note);
    if (noteError(body.note)) return { problem: noteError(body.note) };
  }
  return !Object.keys(body).length && card.status !== 'fault' ? { problem: '没有要保存的修改。' } : { body };
}

export const loginModeNote = (set, mode) => (mode === 'test' && !set.insiders ? '还没有内测用户，请先在用户管理里打开。' : '改回服务器登录后，没登录过的账号要重新授权。');

export function createCardLogins({ snapshot, openModal, closeModal, toast, refreshState, setModalLocked, session }) {
  const find = (id) => snapshot()?.exclusiveAccounts?.find((a) => a.id === id);

  function manage(card) {
    const over = card.status === 'expired';
    const planFixed = !!card.verifiedAt && card.fault !== 'plan';
    const source = sourceOf(card), sites = snapshot()?.mailWebsites || [];
    openModal('资料与登录', `<div class="form-stack">
      <div class="cell-note"><strong>${esc(card.email)}</strong> · ${esc(exclusivePlan(card))}
        ${card.loginNote ? `<div class="${card.status === 'fault' ? 'cell-error' : 'cell-sub'}">${esc(card.loginNote)}${card.faultAt ? ` · ${esc(fmtDateTime(card.faultAt))}` : ''}</div>` : ''}</div>
      ${over ? '' : `<section><h3 class="field__label">电脑上的登录</h3><div id="card-logins">${loginList(card)}</div></section>`}
      <form class="form-stack" id="card-edit" autocomplete="off">
        <h3 class="field__label">修改资料</h3>
        ${over ? '' : `<div class="field"><label class="field__label" for="card-password">密码</label>
          <input class="input" id="card-password" type="password" autocomplete="new-password" spellcheck="false" placeholder="留空表示不改"></div>
        <div class="field"><label class="field__label" for="card-seed">2FA 验证器密钥</label>
          <input class="input" id="card-seed" type="password" autocomplete="new-password" spellcheck="false" placeholder="留空表示不改"></div>
        <div class="field"><label class="field__label" for="card-source">取码渠道</label>
          <select class="select" id="card-source">${sourceOptions(source, sites, !source)}</select></div>
        <div class="field" id="card-source-field"><label class="field__label" for="card-inbox"></label>
          <input class="input" id="card-inbox" type="password" autocomplete="new-password" spellcheck="false"></div>
        <div class="field"><label class="field__label" for="card-plan">套餐</label>
          <select class="select" id="card-plan" ${planFixed ? 'disabled' : ''}>${card.planType ? '' : '<option value="">未选择</option>'}
            ${[['plus', 'Plus'], ['pro', 'Pro']].map(([id, name]) => `<option value="${id}" ${card.planType === id ? 'selected' : ''}>${name}</option>`).join('')}</select></div>
        ${card.tenantId ? '' : daysField('card-days', card.serviceDays)}
        ${noteField('card-note', card.note)}`}
        ${visibilityField('card-hide', card.hideInfo)}
        <div class="is-warn" role="status" id="card-viewed" hidden>用户已查看过密码，建议更换密码。</div>
        ${card.status === 'fault' ? '<div class="banner banner--info" id="card-clears"><div class="banner__body">保存后会清除异常。已经从用户那里换下来的账号，要换新密码才能重新入库。</div></div>' : ''}
        <div class="form-error" role="alert" id="card-error" hidden></div></form></div>`,
    '<button type="button" class="btn" id="card-close">关闭</button><button type="submit" form="card-edit" class="btn btn--primary" id="card-save">保存修改</button>',
    { accountId: card.id });
    const form = $('#card-edit'), save = $('#card-save'), err = $('#card-error'), list = $('#card-logins');
    const choice = $('#card-source'), address = $('#card-inbox'), hint = () => { address.placeholder = choice.value === source ? '已设置，留空表示不改' : 'https://…'; };
    if (!over) {
      bindSource(choice, $('#card-source-field'));
      choice.addEventListener('change', hint);
      hint();
    }
    const fail = (text) => { err.textContent = text; err.hidden = false; };
    $('#card-close').onclick = closeModal;
    // Only the name in historical orders can still change after expiry.
    const edited = () => over ? editPayload(card, { hideInfo: $('#card-hide').checked }) : editPayload({ ...(find(card.id) || card), serviceDays: card.serviceDays, note: card.note, hideInfo: card.hideInfo }, {
      password: $('#card-password').value, seed: $('#card-seed').value, inbox: address.value, source: choice.value,
      plan: planFixed ? '' : $('#card-plan').value, days: $('#card-days')?.value, note: $('#card-note').value, hideInfo: $('#card-hide').checked });
    const clears = $('#card-clears');
    form.oninput = (event) => {
      err.hidden = true;
      const changes = Object.keys(edited().body || {});
      const seen = (find(card.id) || card).passwordViewed;
      const warning = $('#card-viewed');
      warning.hidden = !seen || card.hideInfo || !$('#card-hide').checked || !!$('#card-password')?.value.trim();
      if (!warning.hidden && event.target.id === 'card-hide') warning.scrollIntoView({ block: 'nearest' });
      if (clears) clears.hidden = changes.length > 0 && changes.every(key => key === 'note' || key === 'hideInfo');
    };
    form.onsubmit = async (e) => {
      e.preventDefault();
      if (save.disabled) return;
      const { body, problem } = edited();
      if (problem) { fail(problem); return; }
      setBusy(save, true, '保存中…');
      setModalLocked(true);
      try {
        const proof = (body.mailSource || body.totpSecret) && proofSite(choice.value, sites), signal = session();
        await api.editExclusive(card.id, body);
        if (proof) mailTrouble(api.checkMailbox, card.id, card.email, proof.name, signal).then(text => { if (text) toast(text, 'error'); });
        if (!form.isConnected) return;
        setModalLocked(false);
        closeModal();
        toast(`${card.email} 的资料已更新`, 'success');
        await refreshState(true);
      } catch (error) {
        if (!form.isConnected) return;
        setModalLocked(false);
        setBusy(save, false);
        fail(error.message);
      }
    };
    if (over) return;
    list.onclick = async (e) => {
      const btn = e.target.closest('[data-login-act]');
      if (!btn || btn.disabled) return;
      const revoke = btn.dataset.loginAct === 'revoke';
      if (revoke && !sure(btn, '确认撤销，这台电脑会退出')) return;
      err.hidden = true;
      setBusy(btn, true, revoke ? '撤销中…' : '续签中…');
      try {
        await (revoke ? api.revokeExclusiveLogin : api.renewExclusiveLogin)(card.id, btn.dataset.login);
        toast(revoke ? '已撤销，几秒后失效' : '已续签，电脑下次启动时会取回', 'success');
      } catch (error) {
        if (form.isConnected) fail(error.message);
      }
      await refreshState(true);
      if (list.isConnected) list.innerHTML = loginList(find(card.id) || card);
    };
  }

  async function settings() {
    let set;
    try { set = await api.clientLogin(); } catch (error) { toast(error.message, 'error'); return; }
    const option = (id, name) => `<label class="checkbox-row"><input type="radio" name="client-login" value="${id}" ${set.mode === id ? 'checked' : ''}><span>${name}</span></label>`;
    openModal('独享账号的登录方式', `<form class="form-stack" id="client-login-form">
      ${option('off', '由服务器登录')}
      ${option('test', '仅内测用户在自己的电脑上登录')}
      ${option('on', '所有用户都在自己的电脑上登录')}
      <p class="field__hint" id="client-login-note" role="status"></p>
      <details class="tenant-advanced"><summary>登录页识别规则</summary>
        <textarea class="textarea mono" id="client-login-rules" rows="10" spellcheck="false" aria-label="登录页识别规则">${esc(set.rules || set.builtinRules)}</textarea>
        <button type="button" class="btn btn--sm" id="client-login-default">恢复默认规则</button></details>
      <div class="form-error" role="alert" id="client-login-error" hidden></div></form>`,
    '<button type="button" class="btn" id="client-login-cancel">取消</button><button type="submit" form="client-login-form" class="btn btn--primary" id="client-login-save">保存</button>');
    const form = $('#client-login-form'), save = $('#client-login-save'), err = $('#client-login-error');
    const rules = $('#client-login-rules');
    const mode = () => form.querySelector('[name=client-login]:checked')?.value;
    const sync = () => { $('#client-login-note').textContent = loginModeNote(set, mode()); err.hidden = true; };
    sync();
    form.onchange = sync;
    $('#client-login-cancel').onclick = closeModal;
    $('#client-login-default').onclick = () => { rules.value = set.builtinRules; };
    form.onsubmit = async (e) => {
      e.preventDefault();
      if (save.disabled) return;
      const body = { mode: mode() };
      const text = rules.value.trim() === set.builtinRules.trim() ? '' : rules.value;
      if (text.trim() !== (set.rules || '').trim()) body.rules = text;
      setBusy(save, true, '保存中…');
      setModalLocked(true);
      try {
        await api.saveClientLogin(body);
        if (!form.isConnected) return;
        setModalLocked(false);
        closeModal();
        toast('登录方式已保存', 'success');
        await refreshState(true);
      } catch (error) {
        if (!form.isConnected) return;
        setModalLocked(false);
        setBusy(save, false);
        err.textContent = error.message;
        err.hidden = false;
      }
    };
  }
  return { manage, settings };
}
