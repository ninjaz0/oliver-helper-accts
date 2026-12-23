// Exclusive cards that are signed in to on their owner's computer: who takes
// part, what the administrator entered, and the logins of the computers.
import { api } from '../api.js';
import { esc, fmtDateTime, setBusy } from '../format.js';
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
      l.state === 'active' ? `${lapsed ? '已于' : '有效到'} ${fmtDateTime(l.atExpiresAt)}${lapsed ? ' 过期' : ''}` : '']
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

/** What changed in the form, or why it cannot be saved. */
export function editPayload(card, values) {
  const body = {};
  if (values.password.trim()) body.password = values.password;
  if (values.seed.trim()) {
    if (!validTOTPSeed(values.seed)) return { problem: '请输入完整的 Base32 验证器密钥，不能使用当期验证码。' };
    body.totpSecret = values.seed;
  }
  if (values.clearInbox) body.inboxUrl = '';
  else if (values.inbox.trim()) {
    if (!/^https:\/\/\S+$/.test(values.inbox.trim())) return { problem: '取信链接应该是 https:// 开头的完整地址。' };
    body.inboxUrl = values.inbox.trim();
  }
  if (values.plan && values.plan !== card.planType) body.plan = values.plan;
  return !Object.keys(body).length && card.status !== 'fault' ? { problem: '没有要保存的修改。' } : { body };
}

export function createCardLogins({ snapshot, openModal, closeModal, toast, refreshState, setModalLocked }) {
  const find = (id) => snapshot()?.exclusiveAccounts?.find((a) => a.id === id);

  function manage(card) {
    const planFixed = !!card.verifiedAt && card.fault !== 'plan';
    openModal('资料与登录', `<div class="form-stack">
      <div class="cell-note"><strong>${esc(card.email)}</strong> · ${esc(exclusivePlan(card))}
        ${card.loginNote ? `<div class="${card.status === 'fault' ? 'cell-error' : 'cell-sub'}">${esc(card.loginNote)}${card.faultAt ? ` · ${esc(fmtDateTime(card.faultAt))}` : ''}</div>` : ''}</div>
      <section><h3 class="field__label">电脑上的登录</h3><div id="card-logins">${loginList(card)}</div></section>
      <form class="form-stack" id="card-edit" autocomplete="off">
        <h3 class="field__label">修改资料</h3>
        <div class="field"><label class="field__label" for="card-password">密码</label>
          <input class="input" id="card-password" type="password" autocomplete="new-password" spellcheck="false" placeholder="留空表示不改"></div>
        <div class="field"><label class="field__label" for="card-seed">2FA 验证器密钥</label>
          <input class="input" id="card-seed" type="password" autocomplete="new-password" spellcheck="false" placeholder="留空表示不改"></div>
        <div class="field"><label class="field__label" for="card-inbox">取信链接（可选）</label>
          <input class="input" id="card-inbox" type="password" autocomplete="new-password" spellcheck="false" placeholder="${card.hasInbox ? '已设置，留空表示不改' : 'https://…'}">
          <div class="field__hint">OpenAI 要求邮箱验证码时，由服务器读取。链接不会发给用户。</div>
          ${card.hasInbox ? '<label class="checkbox-row"><input type="checkbox" id="card-clear-inbox"><span>删除取信链接</span></label>' : ''}</div>
        <div class="field"><label class="field__label" for="card-plan">套餐</label>
          <select class="select" id="card-plan" ${planFixed ? 'disabled' : ''}>${card.planType ? '' : '<option value="">未选择</option>'}
            ${[['plus', 'Plus'], ['pro', 'Pro']].map(([id, name]) => `<option value="${id}" ${card.planType === id ? 'selected' : ''}>${name}</option>`).join('')}</select>
          ${planFixed ? '<div class="field__hint">登录过的账号以登录结果为准</div>' : ''}</div>
        ${card.status === 'fault' ? '<div class="banner banner--info"><div class="banner__body">保存后会清除异常。已经从用户那里换下来的账号，要换新密码才能重新入库。</div></div>' : ''}
        <div class="form-error" role="alert" id="card-error" hidden></div></form></div>`,
    '<button type="button" class="btn" id="card-close">关闭</button><button type="submit" form="card-edit" class="btn btn--primary" id="card-save">保存修改</button>',
    { accountId: card.id });
    const form = $('#card-edit'), save = $('#card-save'), err = $('#card-error'), list = $('#card-logins');
    const fail = (text) => { err.textContent = text; err.hidden = false; };
    $('#card-close').onclick = closeModal;
    form.oninput = () => { err.hidden = true; };
    form.onsubmit = async (e) => {
      e.preventDefault();
      if (save.disabled) return;
      const latest = find(card.id) || card;
      const { body, problem } = editPayload(latest, { password: $('#card-password').value, seed: $('#card-seed').value, inbox: $('#card-inbox').value,
        clearInbox: !!$('#card-clear-inbox')?.checked, plan: planFixed ? '' : $('#card-plan').value });
      if (problem) { fail(problem); return; }
      setBusy(save, true, '保存中…');
      setModalLocked(true);
      try {
        await api.editExclusive(card.id, body);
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
    list.onclick = async (e) => {
      const btn = e.target.closest('[data-login-act]');
      if (!btn || btn.disabled) return;
      const revoke = btn.dataset.loginAct === 'revoke';
      if (revoke && btn.dataset.sure !== '1') {
        btn.dataset.sure = '1';
        btn.textContent = '确认撤销，这台电脑会退出';
        return;
      }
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
    const users = snapshot().tenants.filter((t) => t.userKind === 'exclusive' && !t.isAdmin);
    const computers = snapshot().devices.filter((d) => d.status === 'active' && users.some((t) => t.id === d.tenantId));
    const option = (id, name, text) => `<label class="checkbox-row"><input type="radio" name="client-login" value="${id}" ${set.mode === id ? 'checked' : ''}>
      <span><strong>${name}</strong><br><span class="muted">${text}</span></span></label>`;
    openModal('独享账号的登录方式', `<form class="form-stack" id="client-login-form">
      ${option('off', '由服务器登录', '管理员逐个授权，服务器负责续签和查额度。')}
      ${option('test', '仅试用用户在自己的电脑上登录', '下面选中的用户使用新方式，其他人不变。')}
      <fieldset class="fieldset-plain login-testers" id="client-login-testers">${users.length
        ? users.map((t) => `<label class="checkbox-row"><input type="checkbox" value="${esc(t.id)}" ${set.testers.includes(t.id) ? 'checked' : ''}><span>${esc(t.name)} · ${esc(t.username)}</span></label>`).join('')
        : '<p class="muted">还没有个人独享用户。</p>'}</fieldset>
      ${option('on', '所有用户都在自己的电脑上登录', '录入时选好套餐就能出售，不用逐个授权。首次上号时自动登录，之后由用户的电脑续签和查额度。')}
      <p class="field__hint">用户需要新版客户端，现有 ${computers.length} 台电脑里 ${computers.filter((d) => d.signsIn).length} 台已更新。改回服务器登录后，已经登录的电脑仍可用到服务结束，已交付但没有登录过的账号要由管理员授权。${set.unverified ? `现有 ${set.unverified} 个账号没有登录过，只有用新方式才能出售。` : ''}</p>
      <details class="tenant-advanced"><summary>登录页识别规则</summary>
        <p class="field__hint">OpenAI 改了登录页、自动填写停住时，可以在这里更新，不用发布新客户端。规则只能决定点哪个按钮，不能改变填写密码的网站。</p>
        <textarea class="textarea mono" id="client-login-rules" rows="10" spellcheck="false" aria-label="登录页识别规则">${esc(set.rules || set.builtinRules)}</textarea>
        <button type="button" class="btn btn--sm" id="client-login-default">恢复默认规则</button></details>
      <div class="form-error" role="alert" id="client-login-error" hidden></div></form>`,
    '<button type="button" class="btn" id="client-login-cancel">取消</button><button type="submit" form="client-login-form" class="btn btn--primary" id="client-login-save">保存</button>');
    const form = $('#client-login-form'), save = $('#client-login-save'), err = $('#client-login-error');
    const testers = $('#client-login-testers'), rules = $('#client-login-rules');
    const mode = () => form.querySelector('[name=client-login]:checked')?.value;
    const sync = () => { testers.hidden = mode() !== 'test'; err.hidden = true; };
    sync();
    form.onchange = sync;
    $('#client-login-cancel').onclick = closeModal;
    $('#client-login-default').onclick = () => { rules.value = set.builtinRules; };
    form.onsubmit = async (e) => {
      e.preventDefault();
      if (save.disabled) return;
      const body = { mode: mode(), testers: [...testers.querySelectorAll('input:checked')].map((el) => el.value) };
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
