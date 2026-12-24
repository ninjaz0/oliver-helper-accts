// Observed exit addresses (docs/egress-ip): a column in the device list and the
// time line of a user. Addresses stay in this module. They are dropped when the
// screen is left, another user is chosen or the session ends.
import { api } from '../api.js';
import { esc, shortID } from '../format.js';
import { morph } from '../motion.js';
import { bandHTML, beijing, credit, passMenu, placeText as place, timelineHTML, unpass } from './ip-view.js';

export { beijing, credit };

const EVERY = 5000;
// An older answer no longer says anything about the present.
const STALE = 12000;
const TIMEOUT = 8000;
const PAGE_SIZE = 100;
const DEVICES_PER_READ = 100;
const DAY = 86400000;
const RETENTION = 180 * DAY;

// Match the store's window rules. The first page follows the clock. Later
// pages keep the query's original window, subject to the hard retention limit.
function trimHistory(h, time) {
  const page = h?.page;
  if (!page || !time) return false;
  const from = Math.max(Date.parse(page.from) || 0, time - (h.trail.length === 1 ? h.days * DAY : RETENTION));
  let changed = false;
  const kept = page.records.filter(r => {
    const end = Date.parse(r.end);
    const visible = r.kind === 'gap' ? r.open || end > from : end >= from;
    if (!visible) return false;
    if (Date.parse(r.start) < from) {
      r.start = new Date(from).toISOString();
      r.startedBeforeWindow = true;
      changed = true;
    }
    if (r.before && (r.startedBeforeWindow || !(Date.parse(r.before.lastSeen) >= from))) {
      delete r.before;
      changed = true;
    }
    return true;
  });
  if (kept.length !== page.records.length) {
    page.total = Math.max(kept.length, page.total - (page.records.length - kept.length));
    page.records = kept;
    page.expired = true;
    changed = true;
  }
  return changed;
}

// The state of what is on screen, without the DOM. An answer is dropped if
// the screen has changed since it was asked for.
export function createExitModel({ client = api, changed, denied = () => {}, now = Date.now }) {
  const m = { target: null, current: null, signedIn: null, asOf: '', failed: '', history: null };
  let epoch = 0;
  let okAt = 0;
  let serverAt = 0;
  let syncedAt = 0;
  let missed = false;
  let reading;
  let paging;

  // During a failed refresh advance from the last server timestamp. Never
  // compare a record with the administrator's local calendar or time zone.
  function serverNow() {
    return serverAt && serverAt + Math.max(0, now() - syncedAt);
  }

  function syncClock(iso) {
    const at = Date.parse(iso);
    if (at >= serverAt) {
      serverAt = at;
      syncedAt = now();
    }
  }

  function cancelReads() {
    epoch++;
    reading?.abort();
    paging?.abort();
    reading = paging = undefined;
  }

  function close() {
    cancelReads();
    serverAt = 0;
    Object.assign(m, { target: null, current: null, signedIn: null, asOf: '', failed: '', history: null });
  }

  // Remember only stable record IDs while paging. A segment trimmed by
  // retention can move behind the cursor even if it was already displayed.
  function firstPage() {
    return { trail: [{ cursor: '' }], seen: new Set(), news: false };
  }

  // target is { devices } for the list or { tenantId, deviceId } for one user.
  function open(target) {
    close();
    m.target = target;
    if (target.tenantId) {
      m.history = {
        deviceId: target.deviceId || '', family: 0, days: target.days || 180,
        ...firstPage(), page: null, revision: 0, busy: false, failed: '',
      };
      load();
    }
    read();
    changed();
  }

  async function ask({ tenantId, devices }, poll, opts) {
    if (tenantId) return client.egressCurrent({ tenantId, poll }, opts);
    // Without any device only whether something can be recorded at all.
    if (!devices.length) return client.egressCurrent({ poll }, opts);
    let all;
    for (let i = 0; i < devices.length; i += DEVICES_PER_READ) {
      const deviceIds = devices.slice(i, i + DEVICES_PER_READ).join(',');
      const got = await client.egressCurrent({ deviceIds, poll }, opts);
      if (got.problem) return got;
      all = { ...got, devices: [...(all?.devices || []), ...(got.devices || [])] };
    }
    return all;
  }

  async function read(poll = false) {
    const manual = !poll && Boolean(m.history?.page);
    const trimmed = trimHistory(m.history, serverNow());
    if (m.current && now() - okAt > STALE) {
      m.current = null;
      changed();
    } else if (trimmed) changed();
    if (reading || !m.target) return;
    const mine = epoch;
    reading = new AbortController();
    try {
      const got = await ask(m.target, poll, { signal: reading.signal, timeoutMs: TIMEOUT });
      if (mine !== epoch) return;
      syncClock(got.serverTime);
      if (got.problem) throw new Error(got.problem);
      okAt = now();
      missed = false;
      const signedIn = new Set((got.devices || []).map((d) => d.id));
      Object.assign(m, { current: got, signedIn, asOf: got.serverTime, failed: '' });
      follow(got, manual);
    } catch (err) {
      if (mine !== epoch) return;
      if ([401, 403, 404, 409].includes(err.status)) return clearResults(err.message);
      trimHistory(m.history, serverNow());
      // Without any answer the next poll is asked first, a moment later.
      const quiet = poll && err.status === 0 && !missed;
      missed = err.status === 0;
      Object.assign(m, { current: null, failed: quiet ? m.failed : err.message || '读取失败' });
    } finally {
      if (mine === epoch) {
        reading = undefined;
        changed();
      }
    }
  }

  // A successful read must not restore the other request's results after
  // access was revoked or the user was deleted.
  function clearResults(failed) {
    cancelReads();
    serverAt = 0;
    Object.assign(m, { current: null, signedIn: null, asOf: '', failed });
    if (m.history) Object.assign(m.history, { ...firstPage(), deviceId: '', page: null, revision: 0, busy: false, failed });
    changed();
    denied();
  }

  // follow carries what is new in the present over to the history on screen.
  function follow(got, manual) {
    const h = m.history;
    if (!h) return;
    const revision = got.revision || 0;
    const missing = h.deviceId && !m.signedIn.has(h.deviceId) && !got.past?.some(d => d.id === h.deviceId);
    // The store removes the tenant revision with its last observation.
    // Cancel older reads before dropping an expired filter or page.
    if (missing || revision < h.revision) {
      Object.assign(h, firstPage(), { deviceId: missing ? '' : h.deviceId, page: null, revision: 0 });
      // Changing from one device to the whole user is a new audited read.
      return load(!missing);
    }
    if (!h.page) {
      if (!paging) load(true); // The server is back.
      return;
    }
    const seen = new Map((got.devices || []).flatMap((d) => d.families || []).map((f) => [f.record, f.lastSeen]));
    for (const r of h.page.records) {
      if (r.open && seen.get(r.id)) r.end = seen.get(r.id);
    }
    trimHistory(h, serverNow());
    // An older page stays as it is, or its rows would move while being read.
    if (h.trail.length > 1) {
      if (revision > h.revision) h.news = true;
    } else if (!paging && (manual || h.page.expired || h.failed || revision > h.revision)) load(true);
  }

  async function load(poll = false) {
    const h = m.history;
    paging?.abort();
    const controller = paging = new AbortController();
    h.busy = !poll;
    try {
      let cursor = h.trail.at(-1).cursor;
      let got, records;
      const skipped = new Set();
      for (;;) {
        got = await client.egressHistory({
          tenantId: m.target.tenantId, deviceId: h.deviceId, family: h.family, days: h.days,
          limit: PAGE_SIZE, cursor, poll,
        }, { signal: controller.signal, timeoutMs: TIMEOUT });
        if (paging !== controller) return;
        if (got.problem) throw new Error(got.problem);
        records = (got.records || []).filter((r) => !h.seen.has(r.id));
        if (records.length || !got.next || !got.records?.length) break;
        // Skip a duplicate-only page without adding another Back step.
        if (skipped.has(got.next) || skipped.size >= h.seen.size) throw new Error('翻页位置无效，请重新查询');
        skipped.add(got.next);
        cursor = got.next;
      }
      Object.assign(h, { page: { ...got, records }, failed: '' });
      if (h.trail.length === 1) {
        syncClock(got.asOf);
        Object.assign(h, { revision: got.revision || 0, news: false });
      }
      trimHistory(h, serverNow());
    } catch (err) {
      if (paging !== controller) return;
      if ([401, 403, 404, 409].includes(err.status)) return clearResults(err.message);
      h.failed = err.message || '读取失败';
      if (!poll) h.page = null;
    } finally {
      if (paging === controller) {
        paging = undefined;
        h.busy = false;
        changed();
      }
    }
  }

  function filter(change) {
    Object.assign(m.history, change, firstPage(), { page: null, failed: '' });
    load();
    changed();
  }

  // turn goes one page on (1), back (-1), to the first page (0) or tries the
  // same one again.
  function turn(step) {
    const { trail, page, seen, busy } = m.history;
    if (busy) return;
    if (step > 0 && page?.next) {
      const previous = page.records.map((r) => r.id);
      for (const id of previous) seen.add(id);
      trail.push({ cursor: page.next, previous });
    }
    if (step < 0 && trail.length > 1) {
      for (const id of trail.pop().previous) seen.delete(id);
    }
    if (step === 0) Object.assign(m.history, firstPage());
    load();
    changed();
  }

  return Object.assign(m, { open, close, read, filter, turn });
}

// --- Markup ---

const placeText = p => place(p) || '地区未知';
const tag = (family) => `<span class="exit-tag">IPv${family}</span>`;

const STATES = {
  waiting: ['本轮待测', '正在等待本轮的样本'],
  unknown: ['本轮未知', '未收到有效样本'],
  stopped: ['已停止', '软件已退出或账号已退出登录'],
  unconfigured: ['入口未配置', '服务器没有设置此地址族的观测入口'],
  never: ['未上报', '此设备还没有开始观测，客户端可能需要更新'],
};

function family(f) {
  if (f.state === 'seen') {
    return `<div class="exit-line">${tag(f.family)}<div><code>${esc(f.ip)}</code><span class="exit-place">${esc(placeText(f.place))}</span></div></div>`;
  }
  const [label, why] = STATES[f.state] || STATES.unknown;
  return `<div class="exit-line">${tag(f.family)}<div><span class="muted" title="${why}">${label}</span></div></div>`;
}

// A family without an entry is left out, unless there is nothing else.
function configured(items = []) {
  const found = items.filter((x) => x.state !== 'unconfigured');
  return found.length ? found : items;
}

// exitCell shows the addresses of a device in the list.
export function exitCell(all) {
  const families = configured(all);
  if (!families.length) return '<span class="muted">—</span>';
  const [first] = families;
  if (first.state !== 'seen' && families.every((f) => f.state === first.state)) {
    const [label, why] = STATES[first.state] || STATES.unknown;
    return `<span class="muted" title="${why}">${label}</span>`;
  }
  return families.map(family).join('');
}

// notes explain why a family is unknown everywhere.
export function exitNotes(m) {
  const out = [];
  if (m.failed) {
    out.push(`${m.failed}。${m.asOf ? `最近一次成功读取于 ${beijing(m.asOf).slice(11)}。` : ''}`);
  }
  for (const e of m.current?.entries || []) {
    if (e.state === 'problem') out.push(`IPv${e.family} 观测入口异常，部分设备可能暂时没有出口 IP。原因：${e.reason}。`);
  }
  return out.map((text) => `<div class="usage-note usage-note--warn" role="status"><svg class="icon"><use href="#i-alert"></use></svg><span>${esc(text)}</span></div>`).join('');
}

const option = (value, label, selected) => `<option value="${esc(value)}" ${String(value) === String(selected) ? 'selected' : ''}>${esc(label)}</option>`;

/** The computers of a user, present ones first. The same name is told apart. */
export function deviceChoices(current, chosen) {
  const devices = [...(current?.devices || []), ...(current?.past || []).map((d) => ({ ...d, past: true }))];
  const label = (d) => d.name + (d.past ? ' · 已移除' : '');
  const count = new Map();
  for (const d of devices) count.set(label(d), (count.get(label(d)) || 0) + 1);
  const one = (id, text, dot = '') => `<button type="button" class="segmented__item${id === chosen ? ' is-active' : ''}" data-key="${esc(id || 'all')}" data-exit-device-id="${esc(id)}" aria-pressed="${id === chosen}">${dot}${esc(text)}</button>`;
  if (!devices.length) return '';
  return devices.map((d) => {
    const seen = d.families?.some(f => f.state === 'seen'), [text] = STATES[configured(d.families)[0]?.state] || [''];
    return one(d.id, label(d) + (count.get(label(d)) > 1 ? ` · ${shortID(d.id, 10)}` : ''), d.past ? '' : `<i class="dot ${seen ? 'dot--online' : 'dot--offline'}" title="${seen ? '正在记录' : text}"></i>`);
  }).join('') + (devices.length > 1 ? one('', '全部') : '');
}

const screen = `<div class="ip-user-head"><div class="segmented" id="exit-devices" role="group" aria-label="电脑"></div>
    <div class="ip-user-head__more"><select class="select" id="exit-family" aria-label="筛选地址族" hidden>${option(0, 'IPv4 和 IPv6')}${option(4, 'IPv4')}${option(6, 'IPv6')}</select>
      <select class="select" id="exit-days" aria-label="时间范围">${option(1, '近 24 小时')}${option(7, '近 7 天')}${option(30, '近 30 天')}${option(180, '近 180 天')}</select><span id="exit-pass"></span></div></div>
  <div id="exit-notes"></div>
  <div id="exit-band"></div>
  <div id="exit-rows"></div>
  <div class="exit-pager" id="exit-pager" hidden></div>
  <p class="field__hint exit-foot" id="exit-foot"></p>`;

// --- Screens ---

export function createEgressAdmin({ workspace, snapshot, refreshState }) {
  const $ = (sel) => workspace.querySelector(sel);
  const model = createExitModel({ changed: paint, denied: () => refreshState(true) });
  let timer, chosen = {}, more = null, asked;

  // The rhythm is independent of the state poll, and stops with the page.
  function beat() {
    clearInterval(timer);
    timer = model.target && !document.hidden ? setInterval(() => { model.read(true); if (model.target?.tenantId && Date.now() - asked?.at > 30000) changes(); }, EVERY) : undefined;
  }
  document.addEventListener('visibilitychange', () => {
    beat();
    if (timer) model.read(true);
  });

  function close() {
    asked?.controller.abort();
    asked = more = null;
    model.close();
    beat();
  }

  function reset() {
    close();
    chosen = {};
  }

  function open(target) {
    model.open(target);
    beat();
    if (target.tenantId) changes();
  }

  // What the rules did, for the same user. The time line stands without it.
  async function changes() {
    const { tenantId } = model.target, days = model.history.days, mine = asked = { controller: new AbortController(), at: Date.now() };
    try {
      const got = await api.ipChanges({ tenantId, days }, { signal: mine.controller.signal, timeoutMs: TIMEOUT });
      if (mine !== asked) return;
      more = got;
      paint();
    } catch { /* asked again in half a minute */ }
  }

  // Unchanged markup is left alone, so a selected address stays selected.
  function put(el, html) {
    if (!el || el.exitMarkup === html) return;
    if (el.id === 'exit-pass' && more && el.querySelector('.menu:popover-open, [data-busy]')) return;
    if (el.id === 'exit-rows' && model.history?.page) {
      const selection = document.getSelection();
      if (!selection.isCollapsed && el.contains(selection.anchorNode)) return;
    }
    if (el.exitMarkup === undefined) el.innerHTML = html; else morph(el, html);
    el.exitMarkup = html;
  }

  function list(snap) {
    const ids = (devices) => devices.map((d) => d.id);
    const signedIn = ids(snap.devices.filter((d) => d.status === 'active'));
    // Any device will do to learn whether anything can be recorded at all.
    const devices = signedIn.length ? signedIn : ids(snap.devices.slice(0, 1));
    if (model.target?.devices) {
      model.target.devices = devices;
      paint();
    } else {
      open({ devices });
    }
  }

  function user() {
    if (!$('#exit-rows')) {
      workspace.innerHTML = screen;
      $('#exit-devices').onclick = (e) => {
        const btn = e.target.closest('[data-exit-device-id]');
        if (btn && btn.dataset.exitDeviceId !== model.history.deviceId) model.filter({ deviceId: btn.dataset.exitDeviceId });
      };
      $('#exit-family').onchange = (e) => model.filter({ family: Number(e.target.value) });
      $('#exit-days').onchange = (e) => { more = null; model.filter({ days: Number(e.target.value) }); changes(); };
      $('#exit-pager').onclick = $('#exit-rows').onclick = (e) => {
        const { exitTurn } = e.target.closest('button')?.dataset || {};
        if (exitTurn) model.turn(exitTurn === 'again' ? undefined : Number(exitTurn));
      };
    }
    if (model.target?.tenantId !== chosen.tenantId) open({ days: 7, ...chosen });
    else paint();
  }

  function paint() {
    if (model.target?.devices) paintList();
    else if (model.target) paintUser();
  }

  function paintList() {
    if (!$('#exit-notes')) return;
    const devices = new Map((model.current?.devices || []).map((d) => [d.id, d.families]));
    for (const cell of workspace.querySelectorAll('[data-exit-device]')) {
      put(cell, model.current ? exitCell(devices.get(cell.dataset.exitDevice))
        : `<span class="muted">${model.failed ? '服务暂不可用' : '读取中…'}</span>`);
    }
    put($('#exit-notes'), exitNotes(model));
    put($('#exit-foot'), model.current && model.target.devices.length ? credit(model.current.geo) : '');
  }

  function paintUser() {
    if (!$('#exit-rows')) return;
    const { current, history: h } = model, tenant = snapshot()?.tenants.find(t => t.id === model.target.tenantId);
    put($('#exit-notes'), exitNotes(model));
    if (current || !model.signedIn) put($('#exit-devices'), deviceChoices(current, h.deviceId));
    $('#exit-devices').hidden = !$('#exit-devices').childElementCount;
    $('#exit-family').hidden = configured(current?.entries).length < 2;
    $('#exit-family').value = String(h.family);
    $('#exit-days').value = String(h.days);
    if (more && tenant) {
      const who = { id: 'user', tenantId: tenant.id, tenant: tenant.name };
      put($('#exit-pass'), more.pass ? unpass(who, 'btn') : passMenu(who, (snapshot().devices || []).filter(d => d.status === 'active').map(d => ({ tenantId: d.tenantId })), { cls: 'btn', at: 'page' }));
    } else put($('#exit-pass'), '');
    paintRows(h);
    put($('#exit-foot'), credit(current?.geo));
  }

  function paintRows(h) {
    const box = $('#exit-rows'), empty = (title) => `<div class="empty"><div class="empty__title">${title}</div></div>`;
    const again = '<button type="button" class="btn btn--sm" data-exit-turn="again">重试</button>';
    // The band shows one computer, up to now.
    put($('#exit-band'), h.page?.records.length && h.trail.length === 1 && (h.deviceId || new Set(h.page.records.map(r => r.deviceId)).size === 1) ? bandHTML({ ...h.page, asOf: model.asOf || h.page.asOf }, more) : '');
    if (!h.page) put(box, h.failed ? `<div class="usage-section-error">${h.failed === model.failed ? '' : esc(h.failed)}<div>${again}</div></div>` : '<div class="usage-loading is-late">读取中…</div>');
    else if (h.page.records.length) put(box, timelineHTML({ ...h.page, asOf: model.asOf || h.page.asOf }, more, { deviceId: h.deviceId }));
    else put(box, empty(h.trail.length > 1 ? '没有更早的记录' : '这段时间没有记录'));
    box.classList.toggle('is-stale', h.busy && Boolean(h.page));

    const at = h.trail.length, pager = $('#exit-pager');
    pager.hidden = !h.page || at === 1 && !h.page.next;
    put(pager, `${h.news ? '<button type="button" class="btn btn--sm" data-exit-turn="0">有新记录，回到最近</button>' : '<span></span>'}<div class="row-actions">${at > 1 ? '<button type="button" class="btn btn--sm" data-exit-turn="-1">更近</button>' : ''}<button type="button" class="btn btn--sm" data-exit-turn="1" ${h.page?.next ? '' : 'disabled'}>更早</button></div>`);
  }

  return {
    choose(tenantId, deviceId = '') { chosen = { tenantId, deviceId }; close(); },
    refresh() { if (model.target) { model.read(); if (model.target.tenantId) changes(); } },
    list, user, close, reset,
  };
}
