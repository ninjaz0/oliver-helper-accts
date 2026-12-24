// The page 「IP 观测」 (docs/ip-quality): the present address of every computer,
// what the rules make of it, one address in full, and the rules themselves.
// The time line of a user is in egress.js, which also owns its data.
import { api } from '../api.js';
import { esc, setBusy } from '../format.js';
import { morph } from '../motion.js';
import { addressHTML, arrange, beijing, detailHTML, footHTML, headHTML, listHTML, notesHTML, rulesHTML, sureHTML } from './ip-view.js';

const EVERY = 5000, TIMEOUT = 8000;

export function createIPAdmin({ workspace, snapshot, egress, preserveView, onHead, redraw, openModal, closeModal, dialogs, runRow, toast }) {
  const $ = (sel) => document.querySelector(sel);
  const wide = window.matchMedia('(min-width: 1240px)');
  let view = { name: 'list' }, data, sorted, failed = '', chosen = '', timer, reading, y = 0, address, active = false, missed = false, marked = 0, soon;

  const alive = () => !!$('#ip-list');
  wide.addEventListener?.('change', () => {
    if (!alive()) return;
    paint();
    if (!wide.matches && chosen && document.activeElement?.dataset.ipOpen === chosen) {
      $('#detail-title')?.focus({ preventScroll: true });
    }
  });
  document.addEventListener('visibilitychange', () => { missed = false; beat(); if (timer) read(true); });

  function beat() {
    clearInterval(timer);
    clearTimeout(soon);
    timer = alive() && !document.hidden ? setInterval(() => read(true), EVERY) : undefined;
  }
  async function read(poll = false) {
    if (reading) return reading.done;
    const mine = reading = { controller: new AbortController() };
    mine.done = (async () => {
      try {
        const got = await api.ipOverview({ poll }, { signal: mine.controller.signal, timeoutMs: TIMEOUT });
        if (mine !== reading) return;
        failed = ''; missed = false;
        // Keep the displayed list and its action targets together during interaction.
        const selection = document.getSelection();
        if (poll && data && !got.problem) {
          if (workspace.querySelector('.menu:popover-open, [data-busy]')) return;
          // Text stays selected long after somebody has copied it.
          if (selection.isCollapsed || !workspace.contains(selection.anchorNode)) marked = 0;
          else if (Date.now() - (marked ||= Date.now()) < 10000) return;
        }
        data = got; sorted = arrange(got);
      } catch (err) {
        if (mine !== reading || err.status === 401) return;
        // Without any answer the next poll is asked first, a moment later.
        if (poll && !err.status && !missed) { missed = true; return; }
        failed = err.message || '读取失败';
        if (err.status === 403) data = sorted = undefined;
      } finally {
        if (mine === reading) {
          reading = undefined;
          if (alive()) preserveView(paint);
          clearTimeout(soon);
          // A score comes within seconds.
          if (timer && data?.computers?.some(c => c.soon)) soon = setTimeout(() => read(true), 2000);
        }
      }
    })();
    return mine.done;
  }

  function stop() {
    clearInterval(timer);
    clearTimeout(soon);
    timer = undefined;
    reading?.controller.abort();
    address?.controller?.abort();
    reading = address = undefined;
  }
  function close() { stop(); egress.close(); data = sorted = undefined; }
  function reset() { active = false; close(); view = { name: 'list' }; chosen = failed = ''; y = 0; }

  // ---------- which page ----------

  function go(next) {
    if (view.name === 'list') y = window.scrollY;
    stop();
    egress.close();
    view = next;
    workspace.replaceChildren();
    redraw();
    window.scrollTo(0, next.name === 'list' ? y : 0);
    if (next.name !== 'list') $('#page-title').focus({ preventScroll: true });
  }
  function back() {
    const from = view, target = from.name === 'address' && from.from?.name === 'user' ? from.from : { name: 'list' };
    go(target);
    const key = from.name === 'address' ? `[data-ip-address="${CSS.escape(from.ip)}"]` : `[data-ip-user="${CSS.escape(from.tenantId)}"]`;
    (workspace.querySelector(key) || $('#page-title')).focus({ preventScroll: true });
  }
  function openUser(tenantId, deviceId) {
    // The computer in use, unless one was chosen. Without any, all of the past.
    const own = snapshot().devices.filter(d => d.tenantId === tenantId && d.status === 'active');
    deviceId ||= (own.find(d => d.hosting) || own.find(d => d.online) || own[0])?.id || '';
    egress.choose(tenantId, deviceId);
    return { name: 'user', tenantId, deviceId };
  }

  function show() {
    const snap = snapshot();
    if (!active) egress.close();
    active = true;
    if (view.name === 'user') {
      const tenant = snap.tenants.find(t => t.id === view.tenantId);
      if (!tenant) { view = { name: 'list' }; egress.close(); workspace.replaceChildren(); return show(); }
      onHead(tenant.name, 'IP 观测');
      egress.user();
      return;
    }
    if (view.name === 'address') {
      onHead(view.ip, view.from?.name === 'user' ? snap.tenants.find(t => t.id === view.from.tenantId)?.name || 'IP 观测' : 'IP 观测', { mono: true, actions: addressActions() });
      if (!$('#ip-address')) { workspace.innerHTML = '<div id="ip-address"><div class="usage-loading is-late">读取中…</div></div>'; readAddress(); }
      return;
    }
    onHead();
    if (!alive()) {
      workspace.innerHTML = `<div class="ip-page"><div class="ip-page__list"><div id="ip-notes"></div><div id="ip-head"></div><div id="ip-list"><div class="usage-loading is-late">读取中…</div></div><p class="field__hint exit-foot" id="ip-foot"></p></div><aside class="detail" id="ip-detail" aria-labelledby="detail-title"></aside></div>`;
      if (data) paint();
      read();
      beat();
    }
  }

  function put(el, html) {
    if (!el || el.shown === html) return;
    if (el.shown === undefined) el.innerHTML = html; else morph(el, html);
    el.shown = html;
  }
  function paint() {
    put($('#ip-notes'), notesHTML(data, failed));
    if (!data || data.problem) {
      chosen = '';
      const pane = $('#ip-detail');
      pane.classList.remove('is-open');
      pane.inert = true;
      for (const id of ['#ip-head', '#ip-foot', '#ip-detail']) put($(id), '');
      if (failed || data) put($('#ip-list'), failed ? '<div class="empty"><button type="button" class="btn" data-ip-again>重试</button></div>' : '');
      return;
    }
    const all = [...sorted.todo, ...sorted.fine];
    let now = all.find(c => c.id === chosen);
    if (!now) { chosen = ''; if (wide.matches) now = sorted.todo[0] || all[0]; }
    put($('#ip-head'), headHTML(data, sorted));
    put($('#ip-list'), listHTML(data, sorted, now?.id));
    put($('#ip-foot'), footHTML(data));
    const pane = $('#ip-detail');
    pane.classList.toggle('is-open', !!now && !!chosen);
    pane.inert = !now || !wide.matches && !chosen;
    if (pane.dataset.shown !== (now?.id || '')) { pane.dataset.shown = now?.id || ''; pane.shown = undefined; pane.scrollTop = 0; }
    put(pane, detailHTML(now, data));
  }
  function closePane() {
    const was = chosen;
    chosen = '';
    paint();
    [...workspace.querySelectorAll('[data-ip-open]')].find(el => el.dataset.ipOpen === was)?.focus({ preventScroll: true });
  }
  document.addEventListener('keydown', (e) => {
    if (e.defaultPrevented || $('#modal').open || wide.matches || !chosen || !alive()) return;
    if (document.querySelector('.menu:popover-open')) return;
    if (e.key === 'Escape') { closePane(); return; }
    const pane = $('#ip-detail');
    if (e.key !== 'Tab' || !pane.contains(e.target) || pane.offsetWidth < document.documentElement.clientWidth) return;
    const items = [...pane.querySelectorAll('button:enabled')].filter(el => el.getClientRects().length);
    if (items.length && (e.target === items.at(e.shiftKey ? 0 : -1) || (e.shiftKey && e.target.id === 'detail-title'))) {
      e.preventDefault();
      items.at(e.shiftKey ? -1 : 0).focus();
    }
  });

  // ---------- one address ----------

  const addressActions = () => {
    const report = address?.got?.latest?.report_url;
    const url = typeof report === 'string' && /^https:\/\/([\w-]+\.)*cleanip\.io\//.test(report) ? report : '';
    return `<button type="button" class="btn" data-ip-lookup><svg class="icon" aria-hidden="true"><use href="#i-refresh"></use></svg>重新查询</button>${url ? `<a class="btn" href="${esc(url)}" target="_blank" rel="noopener noreferrer">CleanIP 报告<svg class="icon" aria-hidden="true"><use href="#i-external"></use></svg></a>` : ''}`;
  };
  async function readAddress() {
    address?.controller?.abort();
    const mine = address = { controller: new AbortController() };
    try {
      const got = await api.ipAddress(view.ip, { signal: mine.controller.signal, timeoutMs: TIMEOUT });
      if (mine !== address || mine.got) return;
      if (got.problem) throw new Error(got.problem);
      mine.got = got;
      drawAddress();
    } catch (err) {
      if (mine !== address || mine.got || err.status === 401) return;
      $('#ip-address').innerHTML = `<div class="usage-section-error">${esc(err.message)}<div><button type="button" class="btn btn--sm" data-ip-address-again>重试</button></div></div>`;
    }
  }
  function drawAddress() {
    if (!$('#ip-address')) return;
    morph($('#ip-address'), addressHTML(address.got));
    onHead(view.ip, undefined, { mono: true, actions: addressActions() });
  }
  function raw() {
    const { history } = address.got, name = h => beijing(h.at).slice(0, 16) + (h.score != null ? `，${h.score} 分` : '');
    const task = openModal('原始返回', `<div class="form-stack"><select class="select" id="ip-raw-at" aria-label="查询时间">${history.map(h => `<option value="${h.id}">${name(h)}</option>`).join('')}</select><pre class="ip-raw" id="ip-raw" tabindex="0"></pre></div>`);
    const at = $('#ip-raw-at'), box = $('#ip-raw');
    const load = async () => {
      const id = at.value;
      box.textContent = '读取中…';
      let text;
      try { text = JSON.stringify((await api.ipRaw(id, { timeoutMs: TIMEOUT, signal: task.signal })).raw, null, 2); } catch (err) { text = err.message; }
      if (box.isConnected && at.value === id) box.textContent = text;
    };
    at.onchange = load;
    load();
  }

  // ---------- the rules ----------

  function rules() {
    const r = structuredClone(data.rules), users = new Map(data.computers.filter(c => c.pass).map(c => [c.tenantId, c]));
    const foot = '<button type="button" class="btn" data-modal-cancel>取消</button><button type="button" class="btn btn--primary" id="ip-save">保存</button>';
    openModal('规则', rulesHTML(r, [...users.values()]), foot);
    const body = $('#ip-line').closest('.ip-rules');
    const draw = () => { r.line = $('#ip-line').value; morph(body.parentElement, rulesHTML(r, [...users.values()])); };
    body.onclick = (e) => {
      const stage = e.target.closest('[data-ip-stage]'), country = e.target.closest('[data-ip-country]'), end = e.target.closest('[data-ip-unpass]');
      if (stage) { r[stage.dataset.ipStage] = stage.dataset.to; draw(); }
      if (country) { r.countries = r.countries.filter(c => c !== country.dataset.ipCountry); draw(); $('#ip-add').focus(); }
      if (end) endPass(end, () => { if (body.isConnected) { users.delete(end.dataset.ipUnpass); draw(); } });
    };
    body.onkeydown = (e) => {
      const stage = e.target.closest?.('[data-ip-stage]'), step = { ArrowRight: 1, ArrowLeft: -1 }[e.key];
      if (!stage || !step) return;
      e.preventDefault();
      const all = [...stage.parentElement.children], next = all[(all.indexOf(stage) + step + all.length) % all.length];
      next.click();
      body.querySelector(`[data-ip-stage="${next.dataset.ipStage}"][data-to="${next.dataset.to}"]`)?.focus();
    };
    body.onchange = (e) => {
      if (e.target.id !== 'ip-add' || !e.target.value) return;
      r.countries = [...r.countries, e.target.value];
      draw();
      $('#ip-add').value = '';
    };
    const save = $('#ip-save');
    save.onclick = async () => {
      const line = Number($('#ip-line').value);
      if (!Number.isInteger(line) || line < 1 || line > 100) return fail('评分要填 1 到 100 的整数');
      if (r.region !== 'off' && !r.countries.length) return fail('至少要有一个地区，或者把这条规则关掉');
      const next = { region: r.region, countries: r.countries, score: r.score, line, version: r.version };
      await working(save, async (_, { signal }) => {
        const { computers } = await api.ipPreview(next, { signal });
        signal.throwIfAborted();
        if (computers.length) return () => sureOf(next, computers);
        await api.ipSaveRules(next, []);
        return saved;
      }, next);
    };
  }
  const fail = (text) => { const el = $('#ip-error'); if (el) { el.textContent = text; el.hidden = false; } };
  // The dialog stays until the server has answered, then goes on with a step.
  async function working(btn, run, next) {
    if (!btn.isConnected || btn.disabled) return;
    const result = await dialogs.runPending(run, { keepOpen: true });
    if (!result || !btn.isConnected) return;
    if (result.ok) result.result();
    else if (next && result.error.code === 'ip_list_changed' && result.error.computers) {
      sureOf(next, result.error.computers, result.error.message);
    }
  }
  // A second tap on Save or on the previous list must not accept a new list.
  function confirmation() {
    const ok = $('#ip-sure');
    ok.disabled = true;
    setTimeout(() => { if (ok.isConnected) ok.disabled = false; }, 500);
    return ok;
  }
  function sureOf(next, computers, why = '') {
    const line = next.line;
    if (!computers.length) { // they have all moved on meanwhile
      openModal('打开自动停用', '<p>现在没有要停用的电脑。</p><div class="form-error" role="alert" id="ip-error" hidden></div>', '<button type="button" class="btn" data-modal-cancel>取消</button><button type="button" class="btn btn--primary" id="ip-sure">打开</button>');
    } else openModal('打开自动停用', sureHTML(computers, line), `<button type="button" class="btn" data-modal-cancel>取消</button><button type="button" class="btn btn--primary" id="ip-sure">停用这 ${computers.length} 台</button>`);
    if (why) fail(why);
    const ok = confirmation();
    ok.onclick = () => working(ok, async () => { await api.ipSaveRules(next, computers.map(c => c.id)); return saved; }, next);
  }
  function saved() { closeModal(); toast('已保存', 'success'); again(); }
  // An answer that is under way is from before the change.
  function again() {
    if (!active) return;
    if (view.name === 'user') egress.refresh();
    else if (alive()) { reading?.controller.abort(); reading = undefined; read(); }
  }

  // ---------- what the buttons do ----------

  function endPass(btn, then) {
    return runRow(btn, '处理中…', btn.dataset.who, async () => { await api.ipUnpass(btn.dataset.ipUnpass); again(); then?.(); return { message: '已取消放行' }; });
  }
  /** Whether a click belonged to this page. */
  function click(e) {
    const at = (name) => e.target.closest(`[data-ip-${name}]`), d = e.target.closest('button')?.dataset || {};
    if (at('open')) { chosen = d.ipOpen; paint(); if (!wide.matches) $('#detail-title')?.focus({ preventScroll: true }); }
    else if (at('close')) closePane();
    else if (at('user')) go(openUser(d.ipUser, d.device));
    else if (at('address')) go({ name: 'address', ip: d.ipAddress, from: view });
    else if (at('address-again')) { workspace.replaceChildren(); show(); }
    else if (at('again')) read();
    else if (at('raw')) raw();
    else if (at('rules')) rules();
    else if (at('pass')) {
      const days = Number(d.days), btn = document.querySelector(`[popovertarget="${CSS.escape(e.target.closest('.menu').id)}"]`);
      runRow(btn, '处理中…', d.who, async () => { await api.ipPass(d.ipPass, days); again(); return { message: days ? `已放行 ${days} 天` : '已放行' }; });
    } else if (at('unpass')) endPass(at('unpass'));
    else if (at('confirm-all')) confirm(at('confirm-all'), sorted.todo.filter(c => c.is.limited));
    else if (at('confirm')) confirm(at('confirm'), sorted.todo.filter(c => c.id === d.ipConfirm));
    else return false;
    return true;
  }
  function confirm(btn, list) {
    if (!list.length) return;
    openModal(list.length > 1 ? `停用 ${list.length} 台电脑` : '停用这台电脑', sureHTML(list, data.rules.line), `<button type="button" class="btn" data-modal-cancel>取消</button><button type="button" class="btn btn--primary" id="ip-sure">停用</button>`);
    const ok = confirmation();
    ok.onclick = () => working(ok, async () => { await api.ipConfirm(list.map(c => c.id)); return () => { closeModal(); toast('已停用', 'success'); setTimeout(again, 1500); }; });
  }
  async function lookup(btn) {
    const ip = view.ip, mine = address;
    if (!mine || btn.disabled) return;
    setBusy(btn, true, '查询中…');
    try {
      const got = await api.ipLookup(ip, { signal: mine.controller.signal });
      if (address === mine) { mine.got = got; drawAddress(); }
    } catch (err) { if (address === mine) toast(err.message, 'error'); }
    if (btn.isConnected) setBusy(btn, false);
  }

  return {
    show, close, reset, click, back, lookup,
    user(tenantId) { view = openUser(tenantId); },
    leave() { if (active) { active = false; view = { name: 'list' }; onHead(); close(); } },
    refresh() { if (view.name === 'address' && address) readAddress(); else if (view.name === 'list' && alive()) read(); },
  };
}
