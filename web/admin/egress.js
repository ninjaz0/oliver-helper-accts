// Observed exit addresses (docs/egress-ip): a column in the device list and a
// page per user. Addresses stay in this module. They are dropped when the
// screen is left, another user is chosen or the session ends.
import { api } from '../api.js';
import { esc, shortID } from '../format.js';

const EVERY = 5000;
// An older answer no longer says anything about the present.
const STALE = 12000;
const TIMEOUT = 8000;
const PAGE_SIZE = 20;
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
  const m = { target: null, enabled: false, current: null, signedIn: null, asOf: '', failed: '', history: null };
  let epoch = 0;
  let okAt = 0;
  let serverAt = 0;
  let syncedAt = 0;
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
        deviceId: target.deviceId || '', family: 0, days: 180,
        ...firstPage(), page: null, revision: 0, busy: false, failed: '',
      };
      load();
    }
    read();
    changed();
  }

  async function ask({ tenantId, devices }, poll, opts) {
    if (tenantId) return client.egressCurrent({ tenantId, poll }, opts);
    let all;
    for (let i = 0; i < devices.length; i += DEVICES_PER_READ) {
      const deviceIds = devices.slice(i, i + DEVICES_PER_READ).join(',');
      const got = await client.egressCurrent({ deviceIds, poll }, opts);
      if (!got.enabled || got.problem) return got;
      all = { ...got, devices: [...(all?.devices || []), ...(got.devices || [])] };
    }
    return all;
  }

  async function read(poll = false) {
    // Observation is switched on with a restart of the server, not in between.
    if (poll && m.current?.enabled === false) return;
    const manual = !poll && Boolean(m.history?.page);
    const trimmed = trimHistory(m.history, serverNow());
    if (m.current && now() - okAt > STALE) {
      m.current = null;
      changed();
    } else if (trimmed) changed();
    if (reading || !m.target || !m.target.tenantId && !m.target.devices.length) return;
    const mine = epoch;
    reading = new AbortController();
    try {
      const got = await ask(m.target, poll, { signal: reading.signal, timeoutMs: TIMEOUT });
      if (mine !== epoch) return;
      if (got.enabled === false) return clearResults('', got);
      m.enabled = got.enabled;
      syncClock(got.serverTime);
      if (got.problem) throw new Error(got.problem);
      okAt = now();
      const signedIn = new Set((got.devices || []).map((d) => d.id));
      Object.assign(m, { current: got, signedIn, asOf: got.serverTime, failed: '' });
      follow(got, manual);
    } catch (err) {
      if (mine !== epoch) return;
      if ([401, 403, 404, 409].includes(err.status)) return clearResults(err.message);
      trimHistory(m.history, serverNow());
      // Only a server that observes answers this way.
      if (err.status === 503) m.enabled = true;
      Object.assign(m, { current: null, failed: err.message || '读取失败' });
    } finally {
      if (mine === epoch) {
        reading = undefined;
        changed();
      }
    }
  }

  // A successful read must not restore the other request's results after
  // access was revoked, the user was deleted, or observation was switched off.
  function clearResults(failed, off) {
    cancelReads();
    serverAt = 0;
    Object.assign(m, { current: off ? { enabled: false, serverTime: off.serverTime } : null, signedIn: null, asOf: '', failed });
    if (off) m.enabled = false;
    if (m.history) Object.assign(m.history, { ...firstPage(), deviceId: '', page: null, revision: 0, busy: false, failed });
    changed();
    if (!off) denied();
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
        if (got.enabled === false) return clearResults('', got);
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

// Times are shown as Beijing time, whatever this computer is set to.
export function beijing(iso) {
  const at = Date.parse(iso);
  return Number.isNaN(at) ? '' : new Date(at + 8 * 3600e3).toISOString().slice(0, 19).replace('T', ' ');
}

const placeText = (p) => (p ? [...new Set([p.country, p.region, p.city])].filter(Boolean).join(' · ') : '地区未知');
const osName = (os) => ({ darwin: 'macOS', windows: 'Windows', linux: 'Linux' })[os] || os || '';
const tag = (family) => `<span class="exit-tag">IPv${family}</span>`;

const STATES = {
  waiting: ['本轮待测', '正在等待本轮的样本'],
  unknown: ['本轮未知', '未收到有效样本'],
  stopped: ['已停止', '软件已退出或账号已退出登录'],
  unconfigured: ['入口未配置', '服务器没有设置此地址族的观测入口'],
  never: ['未启用', '此设备还没有开始观测，客户端可能需要更新'],
};

function family(f, detailed) {
  if (f.state === 'seen') {
    return `<div class="exit-line">${tag(f.family)}<div><code>${esc(f.ip)}</code><span class="exit-place">${esc(placeText(f.place))}</span></div></div>`;
  }
  const [label, why] = STATES[f.state] || STATES.unknown;
  const since = f.state === 'unknown' && f.since ? `，自 ${beijing(f.since).slice(5)} 起` : '';
  return `<div class="exit-line">${tag(f.family)}<div><span class="muted" title="${why}">${label}</span>${detailed ? `<span class="exit-place">${why}${since}</span>` : ''}</div></div>`;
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
  return families.map((f) => family(f)).join('');
}

export function currentRow(d) {
  return `<div class="exit-device">
    <div><div class="cell-main">${esc(d.name)}</div><div class="cell-sub">${esc(osName(d.os))}</div></div>
    <div>${configured(d.families).map((f) => family(f, true)).join('')}</div>
  </div>`;
}

const EVENTS = {
  first: ['首次观测', '所示时间为服务器收到有效样本的时间。'],
  change: ['地址变化', '地址在前次末见与本次首见之间发生变化。'],
  resume: ['恢复观测', '断档后重新收到样本，不能据此确定断档期间的地址。'],
  restart: ['重新开始', '停止观测后重新开始，地址与停止前相同。'],
  gap: ['观测断档', '这段时间没有收到该地址族的有效样本，不能据此判断设备离线。'],
  absent: ['未观测到', '开始观测后一直没有收到该地址族的有效样本，不能据此判断设备没有此类地址。'],
};

// recordRow is one address segment or gap. The end of an open one moves on
// and is filled in by the caller, so that the row itself stays the same.
export function recordRow(r, signedOut) {
  const gap = r.kind === 'gap';
  let [title, hint] = EVENTS[r.event] || EVENTS[gap ? 'gap' : 'first'];
  if (r.startedBeforeWindow) {
    [title, hint] = [gap ? '窗口前已断档' : '窗口前已观测', '本段在所选时间范围之前已经开始，仅展示范围内的部分。'];
  } else if (r.event === 'resume' && r.before && r.before.ip !== r.ip) {
    title = '恢复观测，地址已变';
  }
  const start = beijing(r.start);
  const end = beijing(r.end);
  const sameDay = start.slice(0, 10) === end.slice(0, 10);
  const until = r.open ? '持续至今' : `至 ${sameDay ? end.slice(11) : end.slice(5)}`;
  const row = (name, value) => `<dt>${name}</dt><dd>${value}</dd>`;
  return `<details class="exit-record" data-record="${r.id}">
    <summary>
      <time datetime="${esc(r.start)}">${start.slice(5, 10)}<span>${start.slice(11)}</span></time>
      ${tag(r.family)}
      <span class="exit-what"><b>${title}</b> <span class="cell-sub">${esc(r.deviceName)}${signedOut ? ' · 已退出' : ''}</span><br>
        ${gap ? `<span class="muted">${until}</span>` : `<code>${esc(r.ip)}</code>`}</span>
      <span class="exit-place">${gap ? '无观测' : esc(placeText(r.place))}</span>
      <svg class="icon" aria-hidden="true"><use href="#i-chevron"></use></svg>
    </summary>
    <dl>
      ${r.before && !r.startedBeforeWindow ? row('前次地址', `<code>${esc(r.before.ip)}</code> · ${esc(placeText(r.before.place))}`) + row('前次末见', beijing(r.before.lastSeen)) : ''}
      ${row(r.startedBeforeWindow ? '窗口起点' : gap ? '断档开始' : '首次看到', start)}
      ${r.open && !gap ? `<dt>末次看到</dt><dd data-end="${r.id}"></dd>` : row(gap ? '恢复时间' : '末次看到', r.open ? '尚未恢复' : end)}
      ${r.place?.version ? row('地区数据', esc(r.place.version)) : ''}
      ${row('说明', hint)}
    </dl>
  </details>`;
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

const link = (href, text) => `<a href="${href}" target="_blank" rel="noopener noreferrer">${text}</a>`;

// credit is required by the license wherever regions are shown.
export function credit(geo) {
  if (!geo) return '';
  if (!geo.loaded) return `${esc(geo.problem || '尚未安装地区库')}，地区暂时未知。`;
  return `地区数据：${link('https://db-ip.com', 'IP Geolocation by DB-IP')}，${link('https://creativecommons.org/licenses/by/4.0/', 'CC BY 4.0')}，${esc(geo.version)}，仅保留国家、省州和城市。${geo.stale ? '此版本已过期。' : ''}`;
}

const option = (value, label, selected) => `<option value="${esc(value)}" ${String(value) === String(selected) ? 'selected' : ''}>${esc(label)}</option>`;

// deviceOptions tells computers of the same name apart.
export function deviceOptions(current, selected) {
  const devices = [...(current?.devices || []), ...(current?.past || []).map((d) => ({ ...d, past: true }))];
  const label = (d) => d.name + (d.past ? ' · 已退出' : '');
  const count = new Map();
  for (const d of devices) count.set(label(d), (count.get(label(d)) || 0) + 1);
  return option('', '全部设备', selected) + devices.map((d) => option(d.id, label(d) + (count.get(label(d)) > 1 ? ` · ${shortID(d.id, 10)}` : ''), selected)).join('');
}

const screen = `<div class="exit-head">
    <button type="button" class="btn btn--sm" data-goto-tab="devices">返回设备</button>
    <label>用户 <select class="select select--sm" id="exit-user"></select></label>
    <span class="usage-updated num" id="exit-stamp"></span>
  </div>
  <div id="exit-notes"></div>
  <section class="panel">
    <div class="panel__head"><h2 class="panel__title">当前地址</h2><span class="field__hint">ACCTS 入口观测</span></div>
    <div id="exit-current"></div>
  </section>
  <section class="panel">
    <div class="panel__head">
      <h2 class="panel__title">地址变化</h2>
      <div class="toolbar__group">
        <select class="select select--sm" id="exit-device" aria-label="筛选设备"></select>
        <select class="select select--sm" id="exit-family" aria-label="筛选地址族" hidden>${option(0, '全部地址族')}${option(4, 'IPv4')}${option(6, 'IPv6')}</select>
        <select class="select select--sm" id="exit-days" aria-label="时间范围">${option(1, '近 24 小时')}${option(7, '近 7 天')}${option(30, '近 30 天')}${option(180, '近 180 天')}</select>
      </div>
    </div>
    <div class="exit-strip"><span>按开始时间倒序 · 北京时间</span><span class="num" id="exit-total" role="status"></span></div>
    <div id="exit-rows"></div>
    <div class="exit-pager" id="exit-pager"></div>
  </section>
  <p class="field__hint exit-foot" id="exit-foot"></p>`;

// --- Screens ---

export function createEgressAdmin({ workspace, snapshot, rerender, refreshState }) {
  const $ = (sel) => workspace.querySelector(sel);
  const model = createExitModel({ changed: paint, denied: () => refreshState(true) });
  let timer;
  let chosen = {};

  // The rhythm is independent of the state poll, and stops with the page.
  function beat() {
    clearInterval(timer);
    timer = model.target && !document.hidden ? setInterval(() => model.read(true), EVERY) : undefined;
  }
  document.addEventListener('visibilitychange', () => {
    beat();
    if (timer) model.read(true);
  });

  function close() {
    model.close();
    beat();
  }

  function reset() {
    close();
    chosen = {};
    model.enabled = false;
  }

  function open(target) {
    model.open(target);
    beat();
  }

  // Unchanged markup is left alone, so a selected address stays selected.
  function put(el, html) {
    if (!el || el.exitMarkup === html) return;
    el.innerHTML = html;
    el.exitMarkup = html;
  }

  // putRows shows one element per entry of rows, a Map from id to markup. What
  // stays keeps its element, and with it whether it is open, focused or
  // selected. Normal refreshes insert new rows ahead of the existing ones.
  function putRows(box, rows) {
    const made = document.createElement('template');
    if (box.exitMarkup !== undefined) box.replaceChildren(); // It showed something else.
    box.exitMarkup = undefined;
    const kept = new Map();
    for (const el of [...box.children]) {
      if (rows.has(el.exitID)) kept.set(el.exitID, el);
      else el.remove();
    }
    let at = box.firstElementChild;
    for (const [id, html] of rows) {
      let row = kept.get(id);
      if (row && row !== at) box.insertBefore(row, at);
      if (!row || row.exitMarkup !== html) {
        made.innerHTML = html;
        const now = made.content.firstElementChild;
        row = row ? morph(row, now) : box.insertBefore(now, at);
        Object.assign(row, { exitID: id, exitMarkup: html });
      }
      at = row.nextElementSibling;
    }
  }

  // morph gives old the content of now, touching only what differs, and
  // returns the element that is in the page.
  function morph(old, now) {
    if (old.nodeName !== now.nodeName || old.childNodes.length !== now.childNodes.length) {
      old.replaceWith(now);
      return now;
    }
    if (old.nodeType === Node.TEXT_NODE) {
      if (old.data !== now.data) old.data = now.data;
      return old;
    }
    for (const a of [...old.attributes]) {
      if (a.name === 'open' && old.tagName === 'DETAILS') continue;
      if (!now.hasAttribute(a.name)) old.removeAttribute(a.name);
    }
    for (const a of now.attributes) if (old.getAttribute(a.name) !== a.value) old.setAttribute(a.name, a.value);
    const from = [...now.childNodes];
    [...old.childNodes].forEach((child, i) => morph(child, from[i]));
    return old;
  }

  function list(snap) {
    const ids = (devices) => devices.map((d) => d.id);
    const signedIn = ids(snap.devices.filter((d) => d.status === 'active'));
    // Any device will do to learn whether this server observes at all.
    const devices = signedIn.length ? signedIn : ids(snap.devices.slice(0, 1));
    if (model.target?.devices) {
      model.target.devices = devices;
      paint();
    } else {
      open({ devices });
    }
  }

  function user(snap) {
    if (!$('#exit-current')) {
      workspace.innerHTML = screen;
      $('#exit-user').onchange = (e) => {
        chosen = { tenantId: e.target.value };
        user(snapshot());
      };
      $('#exit-device').onchange = (e) => model.filter({ deviceId: e.target.value });
      $('#exit-family').onchange = (e) => model.filter({ family: Number(e.target.value) });
      $('#exit-days').onchange = (e) => model.filter({ days: Number(e.target.value) });
      $('#exit-pager').onclick = $('#exit-rows').onclick = $('#exit-total').onclick = (e) => {
        const { exitTurn, exitClear } = e.target.closest('button')?.dataset || {};
        if (exitTurn) model.turn(exitTurn === 'again' ? undefined : Number(exitTurn));
        if (exitClear) model.filter({ deviceId: '', family: 0, days: 180 });
      };
    }
    const tenants = snap.tenants;
    if (!tenants.some((t) => t.id === chosen.tenantId)) {
      const first = snap.devices[0]?.tenantId;
      chosen = { tenantId: tenants.some((t) => t.id === first) ? first : tenants[0]?.id };
    }
    const tenantId = chosen.tenantId;
    put($('#exit-user'), tenants.map((t) => option(t.id, t.username ? `${t.name} · ${t.username}` : t.name)).join(''));
    $('#exit-user').value = tenantId;
    if (!tenantId) {
      close();
      workspace.innerHTML = '<div class="empty"><div class="empty__title">暂无用户</div><button type="button" class="btn btn--sm" data-goto-tab="devices">返回设备</button></div>';
      return;
    }
    if (model.target?.tenantId !== tenantId) open({ ...chosen, tenantId });
    else paint();
  }

  function paint() {
    if (model.target?.devices) paintList();
    else if (model.target) paintUser();
  }

  function paintList() {
    const panel = $('[data-exits]');
    if (!panel) return;
    if (panel.dataset.exits !== String(model.enabled)) {
      rerender(); // the column comes or goes
      return;
    }
    if (!model.enabled) return;
    const devices = new Map((model.current?.devices || []).map((d) => [d.id, d.families]));
    for (const cell of workspace.querySelectorAll('[data-exit-device]')) {
      put(cell, model.current ? exitCell(devices.get(cell.dataset.exitDevice))
        : `<span class="muted">${model.failed ? '服务暂不可用' : '读取中…'}</span>`);
    }
    put($('#exit-notes'), exitNotes(model));
    put($('#exit-foot'), model.current ? `出口 IP 是 ACCTS 入口看到的公网地址，软件登录后即观测，与托管是否在线无关。地区为估算值。${credit(model.current.geo)}` : '');
  }

  function paintUser() {
    if (!$('#exit-current')) return;
    const { current, history: h } = model;
    const off = current && !current.enabled;
    $('#exit-stamp').textContent = !model.asOf ? '' : model.failed ? `刷新失败 · 最近成功 ${beijing(model.asOf).slice(11)}` : `每 5 秒刷新 · ${beijing(model.asOf).slice(11)} 更新`;
    put($('#exit-notes'), exitNotes(model));
    const empty = (title, desc = '') => `<div class="empty"><div class="empty__title">${title}</div>${desc && `<div class="empty__desc">${desc}</div>`}</div>`;
    if (current?.devices?.length) putRows($('#exit-current'), new Map(current.devices.map((d) => [d.id, currentRow(d)])));
    else {
      put($('#exit-current'), !current ? `<div class="usage-loading">${model.failed ? '服务暂不可用，当前地址未知' : '读取中…'}</div>`
        : off ? empty('未启用', '服务器没有开启出口 IP 观测。') : empty('暂无设备', '该用户没有已登录的设备。'));
    }
    if (current || !model.signedIn) put($('#exit-device'), deviceOptions(current, h.deviceId));
    $('#exit-family').hidden = configured(current?.entries).length < 2;
    $('#exit-device').value = h.deviceId;
    $('#exit-family').value = String(h.family);
    $('#exit-days').value = String(h.days);
    paintRows(h, off, empty);
    put($('#exit-foot'), `地址由 ACCTS 入口观测。设备按域名或应用分流时，其他程序的出口可能不同。地区由 IP 估算，使用代理时通常是节点所在地，不代表用户的位置。记录保留 180 天。${credit(current?.geo)}`);
  }

  function paintRows(h, off, empty) {
    const box = $('#exit-rows');
    const signedOut = (r) => Boolean(model.signedIn) && !model.signedIn.has(r.deviceId);
    const again = '<button type="button" class="btn btn--sm" data-exit-turn="again">重试</button>';
    if (off) put(box, empty('暂无记录'));
    else if (!h.page) put(box, h.failed ? `<div class="usage-section-error">${esc(h.failed)}<div>${again}</div></div>` : '<div class="usage-loading">读取中…</div>');
    else if (h.page.records.length) putRows(box, new Map(h.page.records.map((r) => [r.id, recordRow(r, signedOut(r))])));
    else if (h.trail.length > 1) put(box, empty('本页没有更多记录', '记录可能已过期或已在前页显示。'));
    else if (h.deviceId || h.family || h.days !== 180) put(box, `<div class="empty"><div class="empty__title">没有符合条件的记录</div><button type="button" class="btn btn--sm" data-exit-clear="1">清除筛选条件</button></div>`);
    else put(box, empty('暂无记录', '该用户近 180 天内没有可显示的出口 IP 记录。'));

    for (const r of h.page?.records || []) {
      const end = box.querySelector(`[data-end="${r.id}"]`);
      if (end && end.textContent !== beijing(r.end)) end.textContent = beijing(r.end);
    }
    box.classList.toggle('is-stale', h.busy && Boolean(h.page));

    const total = h.page ? `${h.page.total}${h.page.totalMore ? '+' : ''} 条记录` : '';
    const late = h.page && (h.failed || model.failed) ? ' · 未更新' : '';
    put($('#exit-total'), h.news ? `<button type="button" class="btn btn--sm" data-exit-turn="0">有新记录，回到第一页</button>` : total + late);
    const at = h.trail.length;
    $('#exit-pager').hidden = !h.page || (!h.page.records.length && at === 1);
    put($('#exit-pager'), `<span class="muted num">第 ${at} 页 · 展开查看首末时间和前次地址</span>
      <div class="row-actions">
        <button type="button" class="btn btn--sm" data-exit-turn="-1" ${at > 1 ? '' : 'disabled'}>上一页</button>
        <button type="button" class="btn btn--sm" data-exit-turn="1" ${h.page?.next ? '' : 'disabled'}>下一页</button>
      </div>`);
  }

  return {
    // enabled says whether the device list has the column.
    get enabled() { return model.enabled; },
    choose(tenantId, deviceId = '') { chosen = { tenantId, deviceId }; close(); },
    refresh() { if (model.target) model.read(); },
    list, user, close, reset,
  };
}
