import { api, createLatestRequest } from '../api.js';
import { bannerHTML, officialURL } from '../banners.js';
import { esc, fmtTime, setBusy } from '../format.js';
import { morph } from '../motion.js';

const groups = { off: '关闭', insiders: '内测用户', all: '所有人' };
const scopes = { chatgpt_login: 'ChatGPT 登录', codex: 'Codex' };
const levels = { degraded: '部分受影响', outage: '用不了' };
const button = (action, label, style = '') =>
  `<button type="button" class="btn btn--sm ${style}" data-incident="${action}">${label}</button>`;
const preview = (level, text) => bannerHTML({ level, text, kind: 'incident', action: 'openai_status' }, true);
const manualText = text => '管理员提醒，' + text;
const actions = {
  hide: '隐藏这次故障', restore: '重新显示', end: '提前结束',
};

export function incidentHTML(data) {
  const { audience, manual, official, problem, hidden, checkedAt } = data;
  const enabled = audience !== 'off';
  const source = `<a class="link-btn" href="${officialURL}" target="_blank" rel="noopener noreferrer">查看官方状态 ↗</a>`;
  const checked = checkedAt && !checkedAt.startsWith('0001-');
  let state = '未开启';
  if (enabled) {
    if (manual) state = `正在手动提醒 · ${fmtTime(manual.expiresAt)} 自动结束`;
    else if (problem) state = esc(problem);
    else if (official) state = hidden ? '已隐藏这次故障' : `正在自动提醒 · ${scopes[official.scope]}`;
    else state = checked ? '官方暂未报告相关故障' : '正在读取官方状态…';
  }
  const line = manual ? preview(manual.level, manualText(manual.text)) :
    official && !hidden && !problem ? preview(official.level, official.text) : '';
  const automatic = official && !manual && !problem;
  return `<div class="incident-row"><h2>OpenAI 故障</h2>
    <div class="incident-actions">${button('audience', '提醒设置')}${enabled ? button('publish', manual ? '修改提醒' : '手动提醒') : ''}</div></div>
    <div class="incident-row"><div class="incident-meta"><span class="${problem && !manual ? 'incident-error' : ''}">${state}</span>
    ${enabled && !manual && checked ? (problem ? fmtTime(data.nextAt) + ' 再试' : fmtTime(checkedAt) + ' 更新') : ''}
    ${source}</div>${manual ? button('end', actions.end, 'btn--ghost-danger') :
    automatic ? button(hidden ? 'restore' : 'hide', hidden ? actions.restore : actions.hide) : ''}</div>
    ${line}${manual && problem ? `<span class="incident-error">${esc(problem)}，${fmtTime(data.nextAt)} 再试</span>` : ''}`;
}

function choice(name, title, values, selected) {
  return `<div class="field"><span class="field__label">${title}</span>
    <div class="segmented" role="radiogroup" aria-label="${title}">${Object.entries(values).map(([key, label]) =>
      `<label class="segmented__item${key === selected ? ' is-active' : ''}"><input type="radio" name="${name}" value="${key}" ${key === selected ? 'checked' : ''}>${label}</label>`).join('')}</div></div>`;
}

function suggestion(scope, level) {
  return scopes[scope] + (level === 'outage' ? ' 暂时用不了' : ' 可能变慢') + '，请稍后再试';
}

function editor(data) {
  const item = data.manual, scope = item?.scope || 'codex', level = item?.level || 'degraded';
  return choice('scope', '受影响的功能', scopes, scope) + choice('level', '影响程度', levels, level) +
    `<label class="field"><span class="field__label">提醒文字</span>
    <input class="input" name="text" required maxlength="40" value="${esc(item?.text || suggestion(scope, level))}"></label>
    <label class="field"><span class="field__label">显示时长</span><select class="select" name="minutes">
    ${item ? `<option value="0" selected>保留原结束时间（${fmtTime(item.expiresAt)}）</option>` : ''}
    <option value="15">15 分钟</option><option value="30">30 分钟</option><option value="60"${item ? '' : ' selected'}>1 小时</option>
    <option value="120">2 小时</option><option value="240">4 小时</option></select></label>
    <div class="field"><span class="field__label">客户看到的提醒</span><div id="incident-preview"></div></div>`;
}

export function createIncidentAdmin({ workspace, openModal, closeModal, setModalLocked, toast }) {
  const reads = createLatestRequest();
  let data, timer;
  const root = () => workspace.querySelector('#openai-status');
  function draw(value) {
    data = value;
    morph(root(), incidentHTML(value));
  }
  async function reload() {
    const task = reads.next('incidents');
    try {
      const value = await api.openaiStatus(task);
      if (reads.isCurrent(task) && root()) draw(value);
    } catch (e) {
      if (!reads.isCurrent(task) || !root() || e.status === 401) return;
      data = null;
      root().innerHTML = `<div class="incident-row" role="alert">${esc(e.message)} ${button('retry', '重试')}</div>`;
    }
  }
  function edit(action) {
    if (action === 'retry') return reload();
    if (!data) return;
    const old = data, settings = action === 'audience', publish = action === 'publish';
    const title = settings ? '提醒设置' : publish ? (old.manual ? '修改提醒' : '手动提醒') : actions[action];
    const body = settings ? choice('audience', '提醒范围', groups, old.audience) + '<p id="incident-off" hidden>关闭会同时结束手动提醒。</p>' :
      publish ? editor(old) : root().querySelector('.bulletin')?.outerHTML || preview(old.official.level, old.official.text);
    const ok = settings ? '保存' : publish ? (old.manual ? '更新提醒' : '发布提醒') : actions[action];
    const task = openModal(title, `<form class="form-stack" id="incident-form">${body}<div class="form-error" role="alert" hidden></div></form>`,
      `<button class="btn" id="incident-cancel">取消</button><button class="btn btn--primary" id="incident-save" type="submit" form="incident-form">${ok}</button>`);
    if (!task) return;
    const form = document.querySelector('#incident-form'), save = document.querySelector('#incident-save');
    const err = form.querySelector('.form-error');
    document.querySelector('#incident-cancel').onclick = closeModal;
    let automatic = !old.manual;
    function sync(e) {
      for (const radio of form.querySelectorAll('input[type=radio]')) radio.parentElement.classList.toggle('is-active', radio.checked);
      if (settings) form.querySelector('#incident-off').hidden = !old.manual || form.elements.audience.value !== 'off';
      if (!publish) return;
      const { text, scope, level } = form.elements;
      if (e?.target === text) automatic = false;
      if (automatic) text.value = suggestion(scope.value, level.value);
      const msg = text.value.trim();
      form.querySelector('#incident-preview').innerHTML = msg ? preview(level.value, manualText(msg)) : '';
      save.disabled = !msg;
    }
    form.oninput = sync;
    sync();
    form.onsubmit = async e => {
      e.preventDefault();
      if (save.disabled) return;
      const body = { action, revision: old.revision, ...Object.fromEntries(new FormData(form)) };
      if (publish) {
        body.minutes = Number(body.minutes);
        if (old.manual) body.id = old.manual.id;
      }
      if (!settings && !publish) body.id = (old.manual || old.official).id;
      setModalLocked(true);
      form.inert = true;
      setBusy(save, true, '保存中…');
      err.hidden = true;
      try {
        const value = await api.changeOpenAIStatus(body);
        if (!form.isConnected) return;
        setModalLocked(false);
        closeModal();
        reads.abort();
        if (root()) draw(value);
        toast('已保存', 'success');
      } catch (e) {
        if (!form.isConnected) return;
        setModalLocked(false);
        form.inert = false;
        setBusy(save, false);
        err.textContent = e.status === 409 ? '提醒已变化，请关闭后重新操作' : e.message;
        err.hidden = false;
        if (e.status === 409) { save.disabled = true; reload(); }
      }
    };
  }
  return {
    show() {
      if (root()) return;
      workspace.innerHTML = '<section id="openai-status" class="incident-admin"><div class="empty is-late">载入中…</div></section>';
      root().onclick = e => {
        const btn = e.target.closest('[data-incident]');
        if (btn) edit(btn.dataset.incident);
      };
      reload();
      clearInterval(timer);
      timer = setInterval(() => { if (!document.hidden) reload(); }, 15000);
    },
    close() { reads.abort(); clearInterval(timer); data = null; },
    reload,
  };
}
