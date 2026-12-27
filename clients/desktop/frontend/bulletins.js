// Both windows use the same state reading. Only a deliberate action calls
// the announcement APIs. A cached snapshot never renews its own deadline.
import { h, fill, btn, call, icon, identityKey, modalOpen, openModal, onWindow, preserveFocus, spinner } from './ui.js';

const detailPrefix = 'announcement:';
const keyOf = b => JSON.stringify([b.id, b.revision]);

export function announcementURL(raw) {
  if (typeof raw !== 'string' || !/^https:\/\//i.test(raw) || /[\s\\\x00-\x1f\x7f]/.test(raw)) return '';
  try {
    const u = new URL(raw);
    return u.protocol === 'https:' && !u.username && !u.password && u.hostname ? u.href : '';
  } catch { return ''; }
}

export function bulletinState(snap, now, invalidBefore) {
  const b = snap?.bulletins;
  if (!snap?.enrolled || snap.view?.lifecycle?.readOnly || snap.stale || snap.busy || !b || !(b.sentAt > invalidBefore && b.sentAt <= now && b.until > now)) return;
  const server = Date.parse(b.serverTime);
  if (!Number.isFinite(server)) return;
  const history = !!(b.hasAnnouncements && b.announcementsVersion && snap.config?.deviceId);
  const rows = [];
  let until = b.until;
  const candidates = Array.isArray(b.banners) ? b.banners : [];
  for (const level of ['outage', 'degraded', 'important', 'normal']) {
    const incident = level === 'outage' || level === 'degraded';
    const kind = incident ? 'incident' : 'announcement';
    if (rows.some(row => row.kind === kind)) continue;
    for (const row of candidates) {
      if (row?.kind !== kind || row.level !== level || !row.id || typeof row.text !== 'string' || !row.text.trim()) continue;
      let expiry = Date.parse(row.expiresAt);
      if (incident) {
        const status = b.openaiStatus;
        if (row.action !== 'openai_status' || status?.id !== row.id || status.level !== level) continue;
        expiry = Math.min(expiry, Date.parse(status.expiresAt));
      } else if (!history || row.action !== 'detail' || !Number.isSafeInteger(row.revision) || row.revision < 1) continue;
      const end = b.sentAt + (expiry - server);
      if (!(end > now)) continue;
      until = Math.min(until, end);
      rows.push(row);
      break;
    }
  }
  return { rows, until, history, version: b.announcementsVersion, more: b.moreAnnouncements || 0 };
}

function date(value) {
  const at = new Date(value);
  return h('time', null, at.toLocaleString('zh-CN', { month: 'numeric', day: 'numeric', hour: '2-digit', minute: '2-digit', hour12: false }));
}

function button(cls, title, click, ...children) {
  return h('button', { type: 'button', class: cls, 'aria-label': title, title, dataset: { fkey: cls }, on: { click } }, ...children);
}

export function createBulletins(session, error, compact = false) {
  const root = h('div', { class: 'bulletins', hidden: true });
  const history = btn({ icon: 'megaphone', title: '历史公告', iconOnly: true, size: 'sm', variant: 'ghost', fkey: 'history', onClick: () => open('') });
  const pending = new Set();
  // Wails creates settings hidden and reveals it after ui_ready. A tray
  // deep link must wait until the window can actually display and read it.
  let shown = false;
  let timer, last, owner, modal, reading, request = 0, invalidBefore = 0, queued;
  function current() {
    if (session.readError || session.coreError || navigator.onLine === false) return;
    return bulletinState(session.snap, Date.now(), invalidBefore);
  }
  const scope = state => state?.history && JSON.stringify([identityKey(session.snap), state.version]);
  const params = (id, revision) => ({ deviceId: session.snap.config.deviceId, version: session.snap.bulletins.announcementsVersion, id, revision });

  function close() {
    queued = undefined;
    reading = undefined;
    request++;
    if (!modal) return;
    modal.close();
    modal = undefined;
    if (document.activeElement === document.body && history.isConnected && !history.hidden) history.focus();
  }
  function invalidate() {
    invalidBefore = Date.now();
    queued = undefined;
    render();
  }
  window.addEventListener('offline', invalidate);
  document.addEventListener('freeze', invalidate);
  document.addEventListener('resume', invalidate);
  window.addEventListener('focus', render);
  document.addEventListener('visibilitychange', render);
  onWindow('ui:hidden', () => { queued = undefined; render(); });
  onWindow('ui:reset', () => { queued = undefined; close(); });
  onWindow('ui:shown', () => { shown = true; render(); });

  function external(target, url) {
    const state = current();
    if (!state || (target === 'announcement' && (!announcementURL(url) || owner !== scope(state)))) return;
    call('open_external', { target, url }).catch(e => error(e.message));
  }

  async function acknowledge(item) {
    const who = scope(current());
    const key = who + keyOf(item);
    if (!who || owner !== who || item.read || pending.has(key)) return;
    pending.add(key);
    try {
      await call('announcement_read', params(item.id, item.revision));
    } catch (e) {
      if (who === scope(current())) error(e.message);
    } finally { pending.delete(key); }
  }

  function detail(item) {
    const url = announcementURL(item.link);
    return h('div', { class: 'bulletin-content' },
      h('div', { class: 'bulletin-meta' }, item.level === 'important' && h('strong', null, '重要'), date(item.startsAt)),
      h('h3', null, item.title),
      item.body && h('div', { class: 'bulletin-body' }, item.body),
      url && button('bulletin-link', url, () => external('announcement', url), h('span', null, url), icon('external')));
  }

  function list(items, now) {
    return h('div', { class: 'bulletin-list' }, items.length ? items.map(item =>
      button('bulletin-entry', item.title, () => open(item.id),
        h('span', { class: 'bulletin-meta' }, item.level === 'important' && h('strong', null, '重要'), date(item.startsAt),
          !item.read && Date.parse(item.expiresAt) > now && h('span', null, '未读')),
        h('span', null, item.title), icon('chevron-right'))) : '暂无公告');
  }

  async function open(id, refresh = false) {
    const state = current();
    if (!state?.history || owner !== scope(state) || (!modal && modalOpen())) return;
    if (compact) {
      const section = id ? detailPrefix + id : 'announcements';
      return call('open_window', { window: 'settings', tab: 'accounts', section }).catch(e => error(e.message));
    }
    const seq = ++request, who = owner;
    if (!refresh) {
      modal ||= openModal({ role: 'dialog', labelledby: 'bulletin-title', onCancel: close });
      modal.dialog.classList.add('bulletin-modal');
      const content = h('div', { class: 'bulletin-scroll' }, spinner());
      const cancel = btn({ icon: 'x', iconOnly: true, title: '关闭', variant: 'ghost', size: 'sm', onClick: close });
      fill(modal.dialog,
        h('div', { class: 'bulletin-head' }, h('h2', { id: 'bulletin-title', class: 'modal__title' }, id ? '公告详情' : '历史公告'), cancel),
        content, id && btn({ label: '历史公告', variant: 'ghost', size: 'sm', onClick: () => open('') }));
      cancel.focus();
      reading = { id, content, identity: identityKey(session.snap) };
    }
    // A changed version may just mean another announcement was published.
    // Keep the page in place while checking whether this item is still there.
    const page = reading;
    page.version = state.version;
    const { content } = page;
    function active() {
      if (seq !== request) return false;
      if (who === scope(current()) && session.visible && !document.hidden) return true;
      page.version = undefined; // retry after the next fresh reading or reveal
      return false;
    }
    try {
      const reply = await call('announcements', params(id));
      if (!active()) return;
      if (reply.changed) {
        if (page.loaded) return close();
        throw new Error('公告已变化，请重新查看');
      }
      const items = reply.items || [];
      if (!id) {
        fill(content, list(items, Date.parse(reply.serverTime)));
        page.loaded = true;
        return;
      }
      const item = items.find(a => a.id === id);
      if (!item) throw new Error('公告已变化，请重新查看');
      if (page.revision !== item.revision || !page.loaded) {
        fill(content, detail(item));
        page.loaded = true;
        page.revision = item.revision;
        acknowledge(item);
      }
    } catch (e) {
      if (!active()) return;
      if (!page.loaded) fill(content, h('div', { class: 'bulletin-head' }, e.message,
        btn({ label: '重试', size: 'sm', variant: 'secondary', onClick: () => open(id) })));
    }
  }

  function row(b, more) {
    const incident = b.kind === 'incident';
    const valid = () => current()?.rows?.some(v => v.kind === b.kind && keyOf(v) === keyOf(b));
    return h('div', { class: 'bulletin bulletin--' + b.level },
      button('bulletin-main ' + b.kind, incident ? b.text + '，查看 OpenAI 官方状态' : b.text,
        () => valid() && (incident ? external('openai_status') : open(b.id)),
        icon(incident ? b.level === 'outage' ? 'alert-circle' : 'alert-triangle' : 'megaphone'),
        h('span', { class: 'ellipsis' }, compact && b.compactText || b.text), icon(incident ? 'external' : 'chevron-right')),
      !incident && more > 0 && button('bulletin-more', '还有 ' + more + ' 条，查看历史公告', () => open(''), '还有 ' + more + ' 条'),
      !incident && b.dismissible && button('bulletin-dismiss', '关闭公告', () => valid() && acknowledge(b), icon('x')));
  }

  function render() {
    clearTimeout(timer);
    const state = current();
    owner = scope(state);
    if (reading) {
      if (reading.identity !== identityKey(session.snap) || !session.snap?.enrolled ||
          ['revoked', 'login_required'].includes(session.snap.connectionState) || (state && !state.history)) {
        close();
      } else if (state?.history && reading.version !== state.version && session.visible && !document.hidden) {
        open(reading.id, true);
      }
    }
    history.hidden = !state?.history;
    const key = JSON.stringify([owner, state?.rows, state?.more]);
    if (last !== key) {
      last = key;
      const focused = root.contains(document.activeElement);
      root.hidden = !state?.rows.length;
      preserveFocus(root, () => fill(root, ...(state?.rows || []).map(b => row(b, state.more))));
      if (focused && !root.contains(document.activeElement)) {
        const fallback = root.querySelector('button') || (compact ? document.querySelector('.pop-foot button') : history);
        fallback?.focus();
      }
    }
    if (state && (compact || session.visible)) timer = setTimeout(render, Math.max(0, state.until - Date.now()));
    if (queued !== undefined && shown && session.visible && session.snap && !document.hidden) {
      const { id, identity } = queued;
      if (identity && identity !== identityKey(session.snap)) {
        queued = undefined;
      } else if (state?.history && (!id || state.rows.some(b => b.kind === 'announcement' && b.id === id))) {
        queued = undefined;
        open(id);
      } else if (!queued.checking) {
        // The tray can receive the new state before the hidden settings
        // window. Recheck the local snapshot once, never poll the server.
        const pending = queued;
        pending.checking = true;
        session.refresh().finally(() => { if (queued === pending) queued = undefined; });
      }
    }
  }

  function navigate(section) {
    const id = section === 'announcements' ? '' : section?.startsWith(detailPrefix) ? section.slice(detailPrefix.length) : undefined;
    queued = id === undefined ? undefined : { id, identity: session.snap && identityKey(session.snap) };
    render();
  }
  return { root, history, render, navigate, close };
}
