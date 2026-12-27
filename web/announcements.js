import { api } from './api.js';
import { createBanners } from './banners.js';
import { esc, fmtDateTime } from './format.js';

export function safeAnnouncementLink(input) {
  if (!input || !/^https:\/\/[^/]/i.test(input) || input.split(/[/?#]/)[2]?.includes('@') || /[\s\\\p{Bidi_Control}\p{Cc}]/u.test(input)) return '';
  try {
    const u = new URL(input);
    return u.protocol === 'https:' && !u.username && !u.password ? u.href : '';
  } catch { return ''; }
}

export function announcementDetail(item, date = fmtDateTime(item.startsAt)) {
  const link = safeAnnouncementLink(item.link);
  return `<article class="announcement-detail">
    <div class="announcement-meta">${item.level === 'important' ? '<strong>重要</strong>' : ''}${esc(date)}</div>
    <h3>${esc(item.title)}</h3>
    ${item.body ? `<p>${esc(item.body)}</p>` : ''}
    ${link ? `<a href="${esc(link)}" target="_blank" rel="noopener noreferrer">${esc(link)} ↗</a>` : ''}
    </article>`;
}

function historyHTML(items) {
  if (!items.length) return '<div class="empty">还没有公告</div>';
  return items.map((item, i) => `<button type="button" class="announcement-entry" data-entry="${i}">
    <span>${item.read ? '' : '<i aria-label="未读"></i>'}${esc(item.title)}</span>
    <time>${esc(fmtDateTime(item.startsAt).slice(5, 10))}</time>
    <svg class="icon" aria-hidden="true"><use href="#i-chevron"></use></svg></button>`).join('');
}

export function createAnnouncements({ root, menu, fallbackFocus, openModal, modal, toast, refresh, epoch }) {
  const banners = createBanners(root, (action, item) => {
    if (action === 'dismiss') acknowledge(item);
    else open(action === 'detail' ? item.id : '');
  });
  menu.onclick = () => open('');
  let dialog, dialogID, version;
  const pending = new Set();
  async function acknowledge(item) {
    const owner = epoch(), key = JSON.stringify([owner, item.id, item.revision]);
    if (item.read || pending.has(key)) return;
    pending.add(key);
    try {
      await api.readAnnouncement(item);
    } catch (e) {
      if (owner === epoch() && ![401, 404, 409].includes(e.status)) toast('未能标为已读，请重试', 'error');
    } finally {
      pending.delete(key);
      if (owner === epoch()) refresh();
    }
  }

  async function open(id) {
    const task = openModal(id ? '公告详情' : '历史公告',
      '<div id="announcement-content"><div class="empty is-late">载入中…</div></div>',
      id ? '<button class="link-btn link-btn--ink" id="announcement-back">历史公告 ›</button>' : '');
    if (!task) return;
    dialog = task;
    dialogID = id;
    const body = document.querySelector('#announcement-content');
    if (id) document.querySelector('#announcement-back').onclick = () => open('');
    try {
      const { items } = await api.announcements(id, task);
      modal.update(task, () => {
        if (id) {
          const item = items.find(row => row.id === id);
          if (!item) throw new Error('公告已撤下');
          body.innerHTML = announcementDetail(item);
          acknowledge(item);
        } else {
          body.innerHTML = historyHTML(items);
          body.onclick = e => {
            const btn = e.target.closest('[data-entry]');
            if (btn) open(items[btn.dataset.entry].id);
          };
        }
      });
    } catch (e) {
      modal.update(task, () => {
        if (e.status === 404) { modal.close(task); refresh(); return; }
        body.innerHTML = '<div class="empty">公告加载失败 <button class="btn btn--sm">重试</button></div>';
        body.querySelector('button').onclick = () => open(id);
      });
    }
  }

  return {
    show(snap, clock) {
      menu.hidden = !snap.hasAnnouncements;
      const changed = version !== snap.announcementsVersion;
      version = snap.announcementsVersion;
      if (dialog && modal.isCurrent(dialog)) {
        if (menu.hidden) modal.close(dialog);
        else if (changed) open(dialogID);
      }
      const rows = (Array.isArray(snap.banners) ? snap.banners : []).map(b => b?.kind === 'announcement' ? { ...b, more: snap.moreAnnouncements } : b);
      const closing = root.querySelector('[data-bulletin=dismiss]:focus-visible');
      banners.show(rows, clock);
      if (closing && !closing.isConnected) {
        (root.querySelector('[data-bulletin=detail], a') || fallbackFocus).focus({ preventScroll: true });
      }
    },
    recheck: banners.recheck,
    clearBanners: banners.clear,
    clear() {
      menu.hidden = true;
      if (dialog && modal.isCurrent(dialog)) modal.close(dialog);
      banners.clear();
    },
  };
}
