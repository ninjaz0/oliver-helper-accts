import { api, createLatestRequest } from '../api.js';
import { esc, setBusy } from '../format.js';
import { morph } from '../motion.js';
import { bannerHTML } from '../banners.js';
import { announcementDetail, safeAnnouncementLink } from '../announcements.js';
import { newBatchId } from './flows.js';

const groups = { all: '所有人', insiders: '内测用户', plus: 'Plus 用户', pro: 'Pro 用户', paid: 'Plus 和 Pro 用户', selected: '指定用户' };
const day = 86400000;
const beijing = ms => new Date(ms + 8 * 3600000).toISOString().slice(0, 16);
const instant = value => value ? Date.parse(value + '+08:00') : NaN;
const short = iso => beijing(Date.parse(iso)).slice(5).replace('T', ' ').replace('-', '/');
const phase = (a, now) => a.withdrawnAt || Date.parse(a.expiresAt) <= now ? '已撤下' : Date.parse(a.startsAt) > now ? '定时' : '进行中';
const button = (action, name, i = '') => `<button type="button" class="link-btn link-btn--ink" data-ann="${action}" data-index="${i}">${name}</button>`;

export function announcementList(items, now, offset, more) {
  const table = items.map((a, i) => {
    const status = phase(a, now);
    const actions = status === '已撤下' ? button('view', '查看', i) :
      button('edit', '编辑', i) + button('withdraw', status === '定时' ? '取消定时' : '撤回', i);
    return `<div class="ann-row" data-key="${esc(a.id)}">
      <span class="ann-status" data-phase="${status}">${status}</span>
      <span class="ann-title">${a.level === 'important' ? '<span class="announcement-tag">重要</span>' : ''}${esc(a.title)}</span>
      <span data-label="发给">${a.audience === 'selected' ? a.recipients.length + ' 人' : groups[a.audience]}</span>
      <span data-label="发布">${short(a.startsAt)}</span><span data-label="撤下">${short(a.withdrawnAt || a.expiresAt)}</span>
      <span data-label="已读人数">${status === '定时' || Date.parse(a.withdrawnAt) < Date.parse(a.startsAt) ? '—' : a.reads}</span>
      <div class="ann-actions">${actions}</div></div>`;
  }).join('');
  return `<h2>公告</h2>${table ? `<div class="ann-row ann-labels"><span>状态</span><span>标题</span><span>发给</span><span>发布</span><span>撤下</span><span>已读人数</span></div>${table}` :
    '<div class="empty">还没有公告</div>'}
    <div class="ann-actions">${offset ? button('prev', '上一页') : ''}${more ? button('next', '下一页') : ''}</div>`;
}

function options(name, label, choices, value) {
  return `<div class="field"><span class="field__label">${label}</span><div class="segmented segmented--fill" role="radiogroup" aria-label="${label}">${Object.entries(choices).map(([id, text]) =>
    `<label class="segmented__item"><input name="${name}" type="radio" value="${id}" ${id === value ? 'checked' : ''}>${text}</label>`).join('')}</div></div>`;
}

const bodyText = value => value.replaceAll('\t', ' ').trim();

function editor(old, active, now, tenants) {
  const schedule = active ? '' : `<div class="ann-pair">
      ${options('level', '级别', { normal: '普通', important: '重要' }, old?.level || 'normal')}
      <label class="field"><span class="field__label">发给</span><select name="audience" class="select">
        ${Object.entries(groups).map(([id, name]) => `<option value="${id}" ${old?.audience === id ? 'selected' : ''}>${name}</option>`).join('')}</select></label></div>
    <div id="ann-users" hidden><input type="search" class="input" placeholder="搜索用户" aria-label="搜索用户">
      <div class="ann-people">${tenants.filter(t => t.status === 'active').map(t =>
        `<label class="checkbox-row"><input type="checkbox" name="recipients" value="${esc(t.id)}" ${old?.recipients?.includes(t.id) ? 'checked' : ''}>${esc(t.name)} · ${esc(t.username || t.id)}</label>`).join('') || '没有可选用户'}</div>
      <div class="ann-selected"></div></div>
    <div class="ann-pair">${options('when', '发布', { now: '现在', later: '定时' }, old ? 'later' : 'now')}
      <label class="field" id="ann-start"><span class="field__label">发布时间（北京时间）</span><input type="datetime-local" class="input" name="start" value="${beijing(old ? Date.parse(old.startsAt) : now + 3600000)}"></label>
      <label class="field"><span class="field__label">自动撤下（北京时间）</span><input type="datetime-local" name="end" class="input" required value="${beijing(old ? Date.parse(old.expiresAt) : now + day)}"></label></div>`;
  return `<div class="ann-layout"><div class="ann-fields">
    <label class="field"><span class="field__label">标题</span><input class="input" name="headline" required maxlength="40" autofocus value="${esc(old?.title)}"></label>
    <label class="field"><span class="field__label">正文 <small>选填</small></span><textarea class="textarea" name="body" maxlength="300" rows="3">${esc(old?.body)}</textarea></label>
    <label class="field"><span class="field__label">链接 <small>选填</small></span><input class="input" name="link" type="url" placeholder="https://" maxlength="2048" value="${esc(old?.link)}"></label>
    <div hidden role="alert" class="form-error" id="ann-link-error">请填写完整的 HTTPS 链接或清空。</div>
    ${schedule}</div><aside class="ann-preview"><h3>客户预览</h3><div id="ann-preview"></div></aside></div>`;
}

export function createAnnouncementAdmin({ workspace, openModal, closeModal, setModalLocked, toast, clock, tenants }) {
  const reads = createLatestRequest();
  const root = () => workspace.querySelector('#announcements');
  let items = [], offset = 0, loading = false, lastRead = -Infinity;

  async function reload() {
    const task = reads.next(offset);
    loading = true;
    lastRead = performance.now();
    try {
      const data = await api.adminAnnouncements(offset, task);
      if (!reads.isCurrent(task) || !root()) return;
      items = data.items;
      morph(root(), announcementList(items, clock.now(), offset, data.more));
    } catch (e) {
      if (!reads.isCurrent(task) || !root() || e.status === 401) return;
      root().innerHTML = '<div class="empty">公告加载失败 ' + button('retry', '重试') + '</div>';
    } finally {
      if (reads.isCurrent(task)) loading = false;
    }
  }

  function edit(action, old) {
    const withdraw = action === 'withdraw', view = action === 'view';
    const now = clock.now(), active = old && phase(old, now) === '进行中';
    const title = withdraw ? (active ? '撤回公告' : '取消定时发布') : view ? '公告详情' : old ? '编辑公告' : '写公告';
    const content = view || withdraw ? announcementDetail(old, beijing(Date.parse(old.startsAt)).replace('T', ' ')) : editor(old, active, now, tenants());
    const submit = withdraw ? (active ? '撤回' : '取消定时') : old ? '保存' : '立即发布';
    const formHTML = `<form id="ann-form">${content}<div class="form-error" id="ann-error" role="alert" hidden></div></form>`;
    const footer = view ? '' : `<button class="btn" id="ann-cancel">${withdraw ? '返回' : '取消'}</button>
      <button type="button" class="btn btn--primary" id="ann-save">${submit}</button>`;
    if (!openModal(title, formHTML, footer) || view) return;
    const form = document.querySelector('#ann-form'), f = form.elements;
    const save = document.querySelector('#ann-save'), error = form.querySelector('#ann-error');
    const base = old ? { id: old.id, revision: old.revision } : { requestId: newBatchId() };
    document.querySelector('#ann-cancel').onclick = closeModal;
    let endChanged = !!old;
    function sync(e) {
      if (withdraw) return;
      error.hidden = true;
      const level = active ? old.level : f.level.value;
      const later = !active && f.when.value === 'later';
      if (!active) {
        for (const r of form.querySelectorAll('[type=radio]')) r.parentElement.classList.toggle('is-active', r.checked);
        form.querySelector('#ann-start').hidden = !later;
        f.start.required = later;
        const users = form.querySelector('#ann-users');
        users.hidden = f.audience.value !== 'selected';
        const search = users.querySelector('input[type=search]').value.toLowerCase();
        for (const label of users.querySelectorAll('label')) label.hidden = !label.textContent.toLowerCase().includes(search);
        users.querySelector('.ann-selected').textContent = '已选 ' + users.querySelectorAll(':checked').length + ' 人';
        if (e?.target === f.end) endChanged = true;
        if (!endChanged && (e?.target === f.start || e?.target.name === 'when')) {
          const time = later ? instant(f.start.value) : clock.now();
          if (Number.isFinite(time)) f.end.value = beijing(time + day);
        }
        if (!old) save.textContent = later ? '定时发布' : '立即发布';
      }
      const title = f.headline.value.trim(), link = f.link.value.trim();
      const invalid = !!link && !safeAnnouncementLink(link);
      form.querySelector('#ann-link-error').hidden = !invalid;
      f.link.setAttribute('aria-invalid', String(invalid));
      save.disabled = invalid || !title;
      const banner = { kind: 'announcement', level, action: 'detail', text: title, dismissible: true };
      const startsAt = active ? Date.parse(old.startsAt) : later ? instant(f.start.value) : clock.now();
      form.querySelector('#ann-preview').innerHTML = !title ? '' :
        `<div inert>${bannerHTML(banner, true)}</div>` + announcementDetail({ title, body: bodyText(f.body.value), link, startsAt, level }, Number.isFinite(startsAt) ? beijing(startsAt).replace('T', ' ') : '—');
    }
    form.oninput = sync;
    sync();
    // Only an explicit activation of the footer button can publish.
    form.onsubmit = e => e.preventDefault();
    form.onkeydown = e => {
      if (e.key === 'Enter' && !e.isComposing && e.target.matches('input[type=search], [name=headline], [name=link]')) e.preventDefault();
    };
    save.onclick = async () => {
      if (save.disabled || form.inert || !form.reportValidity()) return;
      const payload = { action, ...base };
      if (!withdraw) {
        Object.assign(payload, { title: f.headline.value.trim(), body: bodyText(f.body.value), link: f.link.value.trim() });
        if (active) {
          const { level, audience, recipients, startsAt, expiresAt } = old;
          Object.assign(payload, { level, audience, recipients, startsAt, expiresAt });
        } else {
          const starts = f.when.value === 'later' ? instant(f.start.value) : null, ends = instant(f.end.value);
          const recipients = f.audience.value === 'selected' ? new FormData(form).getAll('recipients') : [];
          let message = '';
          if (f.audience.value === 'selected' && !recipients.length) message = '请选择收件人';
          else if (recipients.length > 100) message = '最多选择 100 位用户';
          else if (starts !== null && !(starts > clock.now())) message = '请选择未来的发布时间';
          else if (!(ends > (starts ?? clock.now()))) message = '撤下时间要晚于发布';
          if (message) { error.textContent = message; error.hidden = false; return; }
          Object.assign(payload, { level: f.level.value, audience: f.audience.value, recipients,
            startsAt: starts === null ? undefined : new Date(starts).toISOString(), expiresAt: new Date(ends).toISOString() });
        }
      }
      setModalLocked(true);
      form.inert = true;
      setBusy(save, true, '保存中…');
      error.hidden = true;
      try {
        await api.changeAnnouncement(payload);
        if (!form.isConnected) return;
        setModalLocked(false);
        closeModal();
        if (!old) offset = 0;
        reload();
        toast(withdraw ? '已撤下' : old ? '已保存' : payload.startsAt ? '已定时' : '已发布', 'success');
      } catch (e) {
        if (!form.isConnected) return;
        setModalLocked(false);
        form.inert = false;
        setBusy(save, false);
        error.textContent = e.status === 409 ? '公告已变化，请关闭后重新操作' : e.message;
        error.hidden = false;
        if (e.status === 409) { save.disabled = true; form.oninput = null; reload(); }
      }
    };
  }

  return {
    show() {
      if (root()) {
        if (!loading && performance.now() - lastRead >= 8000) reload();
        return;
      }
      workspace.insertAdjacentHTML('beforeend', '<section id="announcements"><div class="empty is-late">载入中…</div></section>');
      root().onclick = e => {
        const btn = e.target.closest('[data-ann]');
        if (!btn) return;
        const action = btn.dataset.ann;
        if (action === 'retry') return reload();
        if (action === 'prev' || action === 'next') {
          if (loading) return;
          offset = Math.max(0, offset + (action === 'next' ? 50 : -50));
          return reload();
        }
        edit(action, items[Number(btn.dataset.index)]);
      };
      reload();
    },
    close() { reads.abort(); items = []; offset = 0; loading = false; },
    reload, write: () => edit('create'),
  };
}
