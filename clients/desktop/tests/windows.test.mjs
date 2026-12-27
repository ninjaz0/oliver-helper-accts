// Exercise the actual modules against a local DOM and Wails event bus, without a running host.
import assert from 'node:assert/strict';
import { test } from 'node:test';
import { readFileSync } from 'node:fs';

const source = file => readFileSync(new URL('../frontend/' + file, import.meta.url), 'utf8');
const moduleURL = code => 'data:text/javascript;base64,' + Buffer.from(code).toString('base64');
const flush = () => new Promise(resolve => setImmediate(resolve));
const snap = (hostRevision, extra = {}) => ({ hostRevision, version: 'v1', homesVersion: 'h1', config: {},
  serverUrl: 'https://example.test:8443', serverEditable: true, view: { lifecycle: {} }, ...extra });

class Element {
  dataset = {};
  style = { setProperty() {} };
  attrs = {};
  children = [];
  listeners = {};
  names = new Set();
  value = '';
  classList = { add: k => this.names.add(k), remove: k => this.names.delete(k),
    contains: k => this.names.has(k), toggle: (k, on) => on ? this.names.add(k) : this.names.delete(k) };
  constructor(tag) { this.tagName = tag.toUpperCase(); }
  set className(value) { this.names = new Set(value.split(' ')); }
  get childNodes() { return this.children; }
  get firstElementChild() { return this.children[0]; }
  get textContent() { return this.children.map(c => c.textContent ?? c).join(''); }
  set textContent(text) { this.children = [text]; }
  setAttribute(k, v) { this.attrs[k] = v; }
  getAttribute(k) { return this.attrs[k]; }
  hasAttribute(k) { return k in this.attrs; }
  removeAttribute(k) { delete this.attrs[k]; }
  addEventListener(k, fn) { (this.listeners[k] ||= []).push(fn); }
  emit(k, e = {}) { for (const fn of this.listeners[k] || []) fn({ preventDefault() {}, target: this, ...e }); }
  append(...els) { this.children.push(...els); }
  replaceChildren(...els) { this.children = els; }
  insertBefore(el) { this.append(el); }
  remove() { this.removed = true; }
  after(el) { document.body.append(el); }
  replaceWith(el) { this.remove(); document.body.append(el); }
  getBoundingClientRect() { return { top: 5, bottom: 35, height: 30 }; }
  focus() { document.activeElement = this; }
  scrollIntoView() {}
  setSelectionRange() {}
  all() { return [this, ...this.children.flatMap(c => c instanceof Element ? c.all() : [])]; }
  contains(el) { return this.all().includes(el); }
  querySelector(q) {
    if (q === '.section-h > span') return this.children[0].children[0];
    if (q.startsWith('.')) return this.all().find(n => n.names.has(q.slice(1)));
    if (q.includes('data-fkey')) return this.all().find(n => n.dataset.fkey === q.split('"')[1]);
    return this.all().find(n => n.tagName === q.toUpperCase());
  }
}

let instance = 0;
async function page(name, respond = () => undefined) {
  const calls = [], events = {}, ids = {};
  const html = new Element('html'), body = new Element('body');
  html.dataset.window = name;
  globalThis.Node = Element;
  globalThis.CSS = { escape: String };
  globalThis.location = { search: '' };
  globalThis.requestAnimationFrame = fn => fn();
  const doc = globalThis.document = Object.assign(new Element('document'), {
    body, documentElement: html, hasFocus: () => true, activeElement: body,
    createElement: tag => new Element(tag), createTextNode: text => ({ textContent: text }),
    createElementNS: (_, tag) => new Element(tag), getElementById: id => ids[id] || body.all().find(n => n.id === id),
  });
  doc.append(body);
  if (name === 'popover') {
    body.className = 'popover';
    globalThis.ResizeObserver = class { observe() {} };
  }
  const rail = new Element('nav');
  rail.className = 'rail';
  body.append(rail);
  if (name) for (const [, tag, id] of source(name + '.html').matchAll(/<(\w+) [^>]*?id="([^"]+)"/g)) {
    ids[id] = new Element(tag);
    body.append(ids[id]);
  }
  globalThis.window = Object.assign(new Element('window'), { attachErrorLog() {},
    Events: { On: (event, fn) => (events[event] ||= []).push(fn) },
    Call: { ByName: async (_, method, params) => {
      calls.push([method, params]);
      return respond(method, params) ?? (method === 'get_snapshot' ? snap(1) : {});
    } },
  });
  const emit = (event, data) => (events[event] || []).forEach(fn => fn({ data }));
  const ui = moduleURL(source('ui.js').replace("import { Call, Clipboard, Events } from '/wails/runtime.js';",
    'const {Call, Clipboard, Events} = window;')
    .replace("'./motion.js'", JSON.stringify(new URL('../../../web/motion.js', import.meta.url).href)).replace("'./notices.js'", JSON.stringify(moduleURL(source('notices.js')))) + '\n//' + ++instance);
  const shared = await import(ui);
  let app;
  if (name) {
    const withUI = s => s.replace("'./ui.js'", JSON.stringify(ui));
    const checkup = moduleURL(withUI(source('checkup.js')).replace("'./checkup-model.js'", JSON.stringify(moduleURL(source('checkup-model.js')))));
    const replaceUI = s => withUI(s).replace("'./checkup.js'", JSON.stringify(checkup));
    const exports = { login: 'doLogin, session', settings: 'session, switchTo, changeHomes, changeDedicated, feedbackDialog, outbox, setTab, componentsCard, homesCard, expiryDesc, launchDesc, bgDesc',
      popover: 'session, onRowClick, overlay, S, closeDrawers, quit, doSwitch' }[name];
    const cards = JSON.stringify(moduleURL(replaceUI(source('exclusive.js'))));
    const shop = moduleURL(replaceUI(source('shop.js')).replace("'./exclusive.js'", cards)
      .replace("'./qr.js'", JSON.stringify(new URL('../../../web/qr.js', import.meta.url).href)));
    app = await import(moduleURL(replaceUI(source(name + '.js')).replace("'./install.js'", JSON.stringify(moduleURL(replaceUI(source('install.js')))))
      .replace("'./bulletins.js'", JSON.stringify(moduleURL(replaceUI(source('bulletins.js')))))
      .replace("'./exclusive.js'", cards).replace("'./shop.js'", JSON.stringify(shop))
      .replace("'./quota.js'", JSON.stringify(moduleURL(replaceUI(source('quota.js')))))
      .replace('setInterval(() => {', 'void (() => {') + '\nexport { ' + exports + ' };'));
  }
  await flush();
  return { app, shared, ids, calls, emit, body };
}

test('window events require exact routing, broadcasts still reach the session', async () => {
  const { shared, emit } = await page('login');
  const hits = [];
  for (const event of ['ui:shown', 'ui:hidden', 'ui:reset', 'ui:navigate']) {
    shared.onWindow(event, () => hits.push(event));
    for (const target of [undefined, 'settings', 'popover', 'login']) emit(event, { window: target });
  }
  assert.deepEqual(hits, ['ui:shown', 'ui:hidden', 'ui:reset', 'ui:navigate']);
});

async function checkupWindow(respond) {
  const p = await page('settings', respond);
  p.body.className = 'settings';
  const content = new Element('div');
  content.className = 'content';
  p.body.append(content);
  p.app.setTab('env');
  p.calls.length = 0;
  const entry = p.ids['page-actions'].querySelector('[data-fkey="checkup"]');
  entry.emit('click');
  entry.emit('click');
  assert.deepEqual(p.calls.map(c => c[0]), ['checkup']);
  await flush();
  return p;
}

test('checkup cancels on navigation, network or identity change and discards late responses', async () => {
  for (const stop of [p => p.app.setTab('general'), p => p.emit('ui:hidden', { window: 'settings' }),
    p => p.emit('core:push', { event:'snapshot', data:snap(2, { config:{ deviceId:'other' } }) }),
    () => window.emit('offline')]) {
    let resolve;
    const p = await checkupWindow(m => m === 'checkup' ? new Promise(done => { resolve = done; }) : undefined);
    const exam = p.body.querySelector('.exam');
    assert.ok(exam.textContent.includes('正在检查'));
    assert.equal(exam.querySelector('progress').getAttribute('aria-label'), '体检进度');
    stop(p);
    resolve({ site: 'ok', cloud: { result: 'revoked' } });
    await flush();
    assert.equal(p.calls.filter(c => c[0] === 'cancel_checkup').length, 1);
    assert.ok(exam.removed);
    assert.ok(!exam.textContent.includes('登录已失效'));
  }
});

test('checkup previews static content, confirms anonymous destination and distinguishes queued from delivered', async () => {
  const p = await checkupWindow((m, args) => {
    if (m === 'checkup') return { site: 'ok', cloud: { result: 'rejected', error: 'PRIVATE' } };
    if (m === 'preview_report') return { clientReportId:'preview', anonymous:true, destination:'https://example.test',
      title:args.title, description:args.description, os:'windows', arch:'amd64', appVersion:'0.7.5' };
    if (m === 'submit_report') return { status:'queued' };
  });
  const exam = p.body.querySelector('.exam');
  exam.querySelector('.exam-primary').emit('click');
  await flush();
  const modal = p.body.querySelector('.exam-preview');
  assert.match(modal.textContent, /example.test/);
  assert.doesNotMatch(modal.textContent, /PRIVATE/);
  const send = modal.all().find(el => el.tagName === 'BUTTON' && el.textContent === '发送');
  assert.ok(send.disabled);
  assert.deepEqual(p.calls.map(c => c[0]), ['checkup','preview_report']);
  const checkbox = modal.querySelector('input');
  checkbox.checked = true;
  checkbox.emit('change');
  send.emit('click');
  await flush();
  assert.equal(p.calls[2][1].previewId, 'preview');
  assert.equal(p.calls[2][1].includeLogs, false);
  assert.match(exam.textContent, /已排队/);
  assert.doesNotMatch(exam.textContent, /已发送/);
});

test('late reads, older pushes, stale caches and previous sessions cannot win', async () => {
  const reads = [];
  const { shared, emit } = await page('', () => new Promise(resolve => reads.push(resolve)));
  const s = shared.createSession(() => {});
  const one = s.refresh(), two = s.refresh();
  reads[1](snap(2)); await two;
  reads[0](snap(1)); await one;
  assert.equal(s.snap.hostRevision, 2);
  const three = s.refresh();
  emit('core:push', { event: 'snapshot', data: snap(4) });
  reads[2](snap(3)); await three;
  emit('core:push', { event: 'snapshot', data: snap(1) });
  assert.equal(s.snap.hostRevision, 4);
  emit('core:push', { event: 'core_error', data: { message: '离线' } });
  assert.throws(() => s.take(snap(5, { busy: true })), /待核实/);
  assert.equal(s.coreError, '离线');
  assert.equal(s.view.lifecycle.readOnly, true);
  const old = s.epoch;
  s.take(snap(6, { enrolled: true }));
  assert.equal(s.take(snap(7), old), false);
  assert.equal(s.coreError, '');
  assert.equal(s.snap.hostRevision, 6);
});

test('reveal timeout, blur, hidden and reset synchronously restore privacy', async t => {
  t.mock.timers.enable({ apis: ['setTimeout'] });
  const { ids: { password, eye }, emit } = await page('login');
  for (const event of ['timeout', 'blur', 'ui:hidden', 'ui:reset']) {
    password.value = 'fixture';
    eye.emit('click');
    assert.equal(password.type, 'text');
    if (event === 'timeout') t.mock.timers.tick(15000);
    else if (event === 'blur') window.emit('blur');
    else emit(event, { window: 'login' });
    assert.equal(password.type, 'password');
    assert.equal(eye.attrs['aria-label'], '显示密码');
    if (event.startsWith('ui:')) assert.equal(password.value, '');
  }
});

test('login validates HTTPS, clears on edit and every failure, retains account and focus', async () => {
  let message;
  const { app, ids, calls } = await page('login', m => { if (m === 'login_at_server') throw Error(message); });
  const { username, password, server, eye } = ids;
  assert.equal(server.value, 'https://example.test:8443');
  assert.equal(ids.source.textContent, '', 'an ordinary site is not mentioned');
  password.value = 'fixture';
  eye.emit('click');
  server.value = 'http://wrong.test'; server.emit('input');
  assert.equal(password.value, '');
  assert.equal(password.type, 'password');
  username.value = 'demo';
  for (const url of ['http://wrong.test', 'https://user@host', 'https://host:0', 'https://host?query']) {
    server.value = url; password.value = 'fixture';
    await app.doLogin();
    assert.equal(password.value, '');
  }
  assert.ok(!calls.some(([method]) => method === 'login_at_server'));
  server.value = 'https://self.test:9443'; server.emit('input');
  for (message of ['账号或密码错误', '网络超时', '桥接异常']) {
    password.value = 'fixture';
    eye.emit('click');
    const pending = app.doLogin();
    assert.equal(password.type, 'password');
    await pending;
    assert.equal(calls.at(-1)[1].serverUrl, server.value);
    assert.equal(username.value, 'demo');
    assert.equal(password.value, '');
    assert.equal(document.activeElement, password);
  }
});

test('slow prefill does not replace user input or steal focus', async () => {
  const read = Promise.withResolvers();
  const { ids } = await page('login', m => m === 'get_snapshot' ? read.promise : {});
  ids.username.value = 'new'; ids.username.emit('compositionstart');
  ids.password.focus();
  read.resolve(snap(1, { config: { username: 'old' } }));
  await flush();
  assert.equal(ids.username.value, 'new');
  assert.equal(document.activeElement, ids.password);
});

test('account operation is exclusive and only the owner unlocks', async () => {
  const { shared } = await page('');
  const state = {}, pending = Promise.withResolvers();
  const session = shared.createSession(() => {});
  const op = shared.createOperation(state, session, {}, () => {}, () => false);
  const first = op('return', () => pending.promise);
  assert.equal(await op('switch', () => assert.fail()), false);
  assert.equal(state.busy, 'return');
  pending.resolve(true);
  await first;
  assert.ok(!state.busy);
  const item = { id: 'a', source: 'cloud', targetId: 'a', title: 'A' };
  const a = snap(1, { grant: { grantId: 'g', generation: 1 }, view: { switcherItems: [item] } });
  const binding = shared.confirmationKey(a, item);
  a.grant.generation++;
  assert.notEqual(shared.confirmationKey(a, item), binding);
  assert.equal(shared.confirmationKey(a, { ...item, targetId: 'other' }), null);
});

test('settings outbox shows tracking IDs and deletes only the confirmed queued report', async () => {
  const data = { queued: [{ status: 'queued', clientReportId: 'item-a', at: 1 }],
    recent: [{ status: 'sent', clientReportId: 'item-b', id: 'receipt', at: 1 }] };
  const { app, calls } = await page('settings', m => {
    if (m === 'get_report_outbox') return structuredClone(data);
    if (m === 'delete_queued_report') data.queued = [];
  });
  app.setTab('general');
  await flush();
  assert.match(app.outbox.textContent, /receipt/);
  const remove = app.outbox.all().find(el => el.dataset.fkey === 'delete:item-a');
  remove.emit('click'); remove.emit('click');
  await flush();
  assert.deepEqual(calls.filter(([m]) => m === 'delete_queued_report'), [['delete_queued_report', { id: 'item-a' }]]);
  assert.doesNotMatch(app.outbox.textContent, /item-a/);
});

test('429 and queue full retain feedback text and selected crash without dismissal', async () => {
  let error = '429';
  const { app, body, calls } = await page('settings', m => {
    if (m === 'get_pending_crashes') return [{ id: 'crash', at: 1 }];
    if (m === 'submit_report') throw Error(error);
  });
  await app.feedbackDialog({ kind: 'crash' });
  const dialog = body.querySelector('.feedback');
  const desc = dialog.querySelector('textarea');
  desc.value = 'keep this draft';
  const send = dialog.all().find(el => el.textContent === '发送');
  for (error of ['429', '反馈发件箱已满（20 条）']) {
    send.emit('click'); await flush();
    assert.match(dialog.textContent, /限流|发件箱已满/);
    assert.equal(desc.value, 'keep this draft');
    assert.deepEqual(calls.filter(([m]) => m === 'submit_report').at(-1)[1].crashIds, ['crash']);
  }
  assert.ok(!calls.some(([m]) => m === 'dismiss_crash'));
});

test('directory confirmation captures homesVersion and reloads on conflict', async t => {
  t.mock.timers.enable({ apis: ['setTimeout'] });
  const { app, body, calls } = await page('settings', m => {
    if (m === 'set_codex_homes_if_match') throw Error('操作冲突');
  });
  const pending = app.changeHomes(app.session.snap, ['/home/demo'], '添加目录', '/home/demo');
  await flush(); // reads the state again before asking
  assert.equal(document.activeElement.textContent, '取消');
  body.querySelector('.modal').all().find(n => n.tagName === 'BUTTON' && n.textContent === '添加目录').emit('click');
  await pending;
  assert.deepEqual(calls.find(([m]) => m === 'set_codex_homes_if_match')[1], { expectedVersion: 'h1', homes: ['/home/demo'] });
  assert.equal(calls.filter(([m]) => m === 'get_snapshot').length, 4); // before asking, after the answer, after the conflict
  assert.match(body.textContent, /操作冲突/);
  app.setTab('env');
  assert.match(app.homesCard.textContent, /重新核对/);
  assert.match(app.homesCard.textContent, /demo/);
});

test('popover withdraws a changed lease and closing the drawer does not release the operation', async () => {
  const item = { id: 'row', source: 'cloud', targetId: 'other', title: '目标账户' };
  let rev = 0, generation = 1;
  const lease = revision => snap(++rev, { version: 'v' + revision, enrolled: true,
    grant: { grantId: 'g', generation: revision }, view: { hasActiveLease: true, switcherItems: [item] } });
  const task = Promise.withResolvers();
  const { app, calls, emit } = await page('popover', m => {
    if (m === 'get_snapshot') return lease(generation);
    if (m === 'switch_account_if_match') return task.promise;
  });
  await app.onRowClick(item);
  assert.equal(document.activeElement.textContent, '取消');
  generation = 2;
  emit('core:push', { event: 'snapshot', data: lease(2) });
  assert.equal(app.overlay.hidden, true);
  await app.onRowClick(item);
  const done = app.doSwitch(item);
  app.closeDrawers();
  app.onRowClick(item);
  await app.quit.start();
  assert.equal(app.S.drawer, null);
  assert.equal(app.S.busy, 'switch:row');
  assert.deepEqual(calls.at(-1), ['switch_account_if_match', { expectedVersion: 'v2', source: 'cloud', id: 'other' }]);
  task.resolve(lease(3));
  await done;
  assert.equal(app.S.busy, null);
});

test('switching asks only when it costs something, also when ChatGPT was started meanwhile', async () => {
  const item = { id: 'row', source: 'local', targetId: 'other', title: '目标账户' };
  let extra = {}, revision = 1;
  const state = () => snap(++revision, { enrolled: true, view: { lifecycle: {}, switcherItems: [item], ...extra } });
  const { app, calls } = await page('popover', m => m === 'get_snapshot' || m === 'switch_account_if_match' ? state() : undefined);
  const switched = () => calls.filter(([m]) => m === 'switch_account_if_match');
  await app.onRowClick(item);
  assert.deepEqual(switched(), [['switch_account_if_match', { expectedVersion: 'v1', source: 'local', id: 'other' }]]);
  assert.equal(app.S.drawer, null);
  // Started since the last push: the row looked free, the fresh reading does not.
  extra = { restoreRestartsDesktop: true };
  await app.onRowClick(item);
  assert.equal(switched().length, 1);
  assert.equal(app.S.drawer.type, 'switch');
  assert.match(app.overlay.textContent, /会重启 ChatGPT，运行中的任务会中断/);
  app.closeDrawers();
  for (const cost of [{ restartsDesktop: true }, { hasActiveRental: true }]) {
    extra = cost;
    await app.session.refresh();
    await app.onRowClick(item);
    assert.equal(app.S.drawer?.type, 'switch', JSON.stringify(cost));
    app.closeDrawers();
  }
  assert.equal(switched().length, 1);
});

test('two settings clicks cannot switch from a discarded read', async () => {
  const items = ['a', 'b'].map(id => ({ id, title: id, targetId: id, source: 'personal' }));
  const state = n => snap(n, { view: { lifecycle: {}, switcherItems: items } });
  const first = Promise.withResolvers(), second = Promise.withResolvers();
  const replies = [state(1), first.promise, second.promise];
  const { app, calls } = await page('settings', m => m === 'get_snapshot' ? replies.shift() : undefined);
  const a = app.switchTo(items[0]), b = app.switchTo(items[1]);
  first.resolve(state(2));
  await flush();
  second.resolve(state(3));
  await Promise.all([a, b]);
  assert.deepEqual(calls.filter(([m]) => m === 'switch_account_if_match').map(([,params]) => params.id), ['a']);
  assert.equal(calls.filter(([m]) => m === 'get_snapshot').length, 2);
});

test('a personal switch asks before restarting a running desktop even without a cloud login', async () => {
  const item = { id: 'b', title: 'B', source: 'personal', targetId: 'b' };
  let revision = 0;
  const { app, calls } = await page('popover', m => m === 'get_snapshot' ? snap(++revision, {
    enrolled: false, desktopRunning: true, view: { lifecycle: {}, switcherItems: [item] },
  }) : undefined);
  await app.onRowClick(item);
  assert.equal(calls.some(([m]) => m === 'switch_account_if_match'), false);
  assert.match(app.overlay.textContent, /重启 ChatGPT/);
});

test('an idle Mac with only a matching cached snapshot can still switch after a warning', async () => {
  const item = { id: 'b', title: 'B', source: 'cloud', targetId: 'b' };
  let revision = 0;
  const { app, calls } = await page('popover', m => m === 'get_snapshot' ? snap(++revision, {
    enrolled: true, cached: true, view: { lifecycle: {}, switcherItems: [item] },
  }) : undefined);
  await app.onRowClick(item);
  assert.equal(calls.some(([m]) => m === 'switch_account_if_match'), false);
  assert.match(app.overlay.textContent, /重启 ChatGPT/);
  await app.doSwitch(item);
  assert.equal(calls.filter(([m]) => m === 'switch_account_if_match').length, 1);
});

test('a rental switch reads again and retires the question if the restart warning changes', async () => {
  const item = { id: 'a', title: 'A', source: 'personal', targetId: 'a' };
  const state = n => snap(n, { view: { lifecycle: {}, switcherItems: [item], hasActiveRental: true, restoreRestartsDesktop: n === 2 } });
  let rev = 0;
  const { app, emit } = await page('popover', m => m === 'get_snapshot' ? state(++rev) : undefined);
  await app.onRowClick(item);
  assert.match(app.overlay.textContent, /空出来.*重启 ChatGPT/);
  emit('core:push', { event: 'snapshot', data: state(3) });
  assert.equal(app.S.drawer, null);
});

test('failed, changed and hidden switch reads never become a new confirmation', async t => {
  t.mock.timers.enable({ apis: ['setTimeout'] });
  const item = { id: 'a', title: 'A', source: 'personal', targetId: 'a' };
  const state = n => snap(n, { view: { lifecycle: {}, switcherItems: [item] } });
  let read = () => state(1);
  const { app, calls, emit } = await page('popover', m => m === 'get_snapshot' ? read() : undefined);
  read = () => { throw Error('offline'); };
  await app.onRowClick(item);
  assert.equal(app.S.drawer, null);
  read = () => ({ ...state(2), grant: { grantId: 'other', generation: 2 } });
  await app.onRowClick(item);
  assert.equal(app.S.drawer, null);
  const late = Promise.withResolvers();
  read = () => late.promise;
  const pending = app.onRowClick(item);
  emit('ui:hidden', { window: 'popover' });
  read = () => state(4);
  emit('ui:shown', { window: 'popover' });
  late.resolve(state(3));
  await pending;
  assert.equal(app.S.drawer, null);
  assert.equal(calls.filter(([m]) => m === 'switch_account_if_match').length, 0);
});

test('pending stop requires a separate explicit choice and keeps the confirmed version', async () => {
  const { shared, calls } = await page('', (method, params) => {
    if (method === 'get_quit_options') return { confirm: true, expectedVersion: 'v1', options: [{ choice: 'ui_only' }] };
    if (method === 'quit_app') return params.acceptPending ? { quitting: true } : {
      pending: true, exit: { localCleaned: true, cloudStatus: 'unconfirmed', systemStatus: 'disabled' } };
  });
  const session = shared.createSession(() => {});
  session.take(snap(1));
  const flow = shared.createQuitFlow(() => {}, session, () => false);
  await flow.start();
  await flow.choose('stop_and_quit');
  assert.ok(flow.pending && flow.acceptPending && !flow.quitting);
  assert.match(flow.pendingText, /本机已停止，账号仍待归还，联网后请重新打开处理/);
  assert.equal(calls.at(-1)[1].expectedVersion, 'v1');
  await flow.choose('stop_and_quit', true);
  assert.equal(flow.quitting, true);
});

test('only a person who closes the question stays after all', async () => {
  const { shared, calls } = await page('', (method) => {
    if (method === 'get_quit_options') return { confirm: true, expectedVersion: 'v1', options: [{ choice: 'quit' }] };
    if (method === 'quit_app') return { pending: true, text: 'ChatGPT 还没有退出', exit: { localCleaned: false } };
  });
  const session = shared.createSession(() => {});
  session.take(snap(1));
  const stays = () => calls.filter(([m]) => m === 'stay').length;
  const prompts = () => calls.filter(([m]) => m === 'quit_app' || m === 'stay').map(([, p]) => p.prompt);
  const flow = shared.createQuitFlow(() => {}, session, () => false);
  await flow.start();
  flow.stay();
  assert.equal(stays(), 0); // nothing has been said yet
  for (const [close, n] of [['cancel', 0], ['reset', 0], ['stay', 1]]) {
    await flow.start();
    await flow.choose('quit');
    assert.ok(flow.pending);
    flow[close]();
    assert.equal(flow.open, false);
    assert.equal(stays(), n, close);
  }
  assert.ok(prompts()[0] && new Set(prompts()).size === 1, 'one question, however often it is asked');
  await flow.start();
  await flow.choose('quit');
  assert.ok(!prompts().slice(0, -1).includes(prompts().at(-1)), 'and the next one is another');
});

test('a cleanup that failed can be tried again or left behind', async () => {
  for (const [choice, latest, now] of [['stop_and_quit', { confirm: true, options: [{ choice: 'stop_and_quit' }, { choice: 'ui_only' }] }, 'ui_only'], ['quit', { confirm: true, options: [{ choice: 'quit' }] }, 'quit']]) {
    const { shared, calls } = await page('', (method, params) => {
      if (method === 'get_quit_options') return { expectedVersion: 'v1', ...latest };
      if (method === 'quit_app') return params.acceptPending ? { quitting: true } : { pending: true, text: '本机清理尚未完成', exit: { localCleaned: false, cloudStatus: 'unconfirmed', systemStatus: 'unconfirmed' } };
    });
    const session = shared.createSession(() => {});
    session.take(snap(1));
    const flow = shared.createQuitFlow(() => {}, session, () => false);
    await flow.start();
    await flow.choose(choice);
    const texts = JSON.stringify(shared.quitContent(flow, { prefix: 'q:' }).at(-1), (k, v) => k === 'parent' || k === 'parentNode' ? undefined : v);
    assert.ok(/重试/.test(texts) && /仍然退出/.test(texts), texts);
    await flow.choose(choice, true);
    assert.equal(flow.quitting, true);
    assert.equal(calls.at(-1)[1].choice, now);
  }
});

test('native hide cancels a slow quit options read', async () => {
  const options = Promise.withResolvers();
  const { app, calls, emit } = await page('popover', m => m === 'get_quit_options' ? options.promise : undefined);
  const pending = app.quit.start();
  assert.equal(app.quit.loading, true);
  emit('ui:hidden', { window: 'popover' });
  options.resolve({ confirm: false });
  await pending;
  assert.ok(!calls.some(([method]) => method === 'quit_app'));
});

test('bound login never sends a server override and hiding during submission invalidates the reply', async () => {
  const task = Promise.withResolvers();
  const { app, ids, emit, calls } = await page('login', m => {
    if (m === 'get_snapshot') return snap(1, { serverEditable: false, serverSource: 'bound' });
    if (m === 'login') return task.promise;
  });
  assert.equal(ids.address.hidden, true);
  ids.username.value = 'demo'; ids.password.value = 'fixture';
  const pending = app.doLogin();
  assert.deepEqual(calls.at(-1), ['login', { username: 'demo', password: 'fixture' }]);
  emit('ui:hidden', { window: 'login' });
  assert.equal(ids.password.value, '');
  assert.equal(ids.username.value, '');
  task.resolve({});
  await pending;
  assert.ok(!calls.some(([method]) => method === 'close_window'));
});

test('a report preview is cleared when the device binding changes', async () => {
  const { app, body, calls, emit } = await page('settings', m => {
    if (m === 'get_report_outbox') return { anonymous: false, diagnosticsAvailable: true };
    if (m === 'preview_report') return { clientReportId: 'fixture' };
  });
  await app.feedbackDialog();
  const dialog = body.querySelector('.feedback');
  dialog.querySelector('textarea').value = 'draft';
  dialog.all().find(n => n.textContent === '查看将发送的内容').emit('click');
  await flush();
  const preview = dialog.querySelector('.feedback-preview');
  assert.match(preview.value, /fixture/);
  emit('core:push', { event: 'snapshot', data: snap(2, { config: { bindingId: 'other' } }) });
  assert.equal(preview.value, '');
  dialog.all().find(n => n.textContent === '发送').emit('click');
  assert.ok(!calls.some(([method]) => method === 'submit_report'));
});

test('clipboard warning uses only local fixed copy', async () => {
  const { shared, emit } = await page('');
  const session = shared.createSession(() => {});
  const messages = [];
  session.onWarning = text => messages.push(text);
  emit('core:push', { event: 'clipboard_warning', data: { message: 'untrusted' } });
  assert.deepEqual(messages, ['剪贴板被占用，请稍后手动清空']);
});

test('a queued older push cannot win over a newer read or clear a subsequent startup error', async () => {
  const read = Promise.withResolvers();
  const { emit, shared } = await page('', () => read.promise);
  const session = shared.createSession(() => {});
  session.take(snap(1));
  const pending = session.refresh();
  emit('core:push', { event: 'snapshot', data: snap(2) });
  emit('core:push', { event: 'core_error', data: { message: '启动失败' } });
  read.resolve(snap(3));
  await pending;
  assert.equal(session.snap.hostRevision, 3);
  assert.equal(session.coreError, '启动失败');
  session.take(snap(4, { cached: true }));
  assert.equal(session.coreError, '启动失败');
  session.take(snap(5));
  assert.equal(session.coreError, '');
});

test('legacy quit retains UI-only and version conflicts require a new decision', async () => {
  let version;
  const { shared, calls } = await page('', (m, p) => {
    if (m === 'get_quit_options') return { confirm: true, expectedVersion: version,
      options: [{ choice: 'stop_and_quit' }, { choice: 'ui_only' }] };
    if (m === 'quit_app' && p.choice === 'stop_and_quit') throw Error('操作冲突，请重新确认');
    if (m === 'quit_app') return { quitting: true };
  });
  const session = shared.createSession(() => {});
  session.take(snap(1, { version: undefined }));
  let q = shared.createQuitFlow(() => {}, session, () => false);
  await q.start();
  assert.ok(q.open);
  assert.deepEqual(q.opts.options, [{ choice: 'ui_only' }]);
  assert.match(q.opts.body, /升级/);
  await q.choose('ui_only');
  assert.ok(q.quitting);
  version = 'v1';
  session.take(snap(2));
  q = shared.createQuitFlow(() => {}, session, () => false);
  await q.start();
  await q.choose('stop_and_quit');
  assert.equal(calls.at(-1)[0], 'get_snapshot');
  assert.ok(!q.open && !q.quitting);
});

test('login puts focus on the invalid field and binds feedback to the visible HTTPS site', async () => {
  let message = '账号不存在';
  const { app, ids, calls } = await page('login', m => { if (m === 'login_at_server') throw Error(message); });
  const { server, username, password, error } = ids;
  for (const [url, name, field] of [['bad', '', server], ['https://b.test', '', username], ['https://b.test', 'fixture', username]]) {
    server.value = url;
    server.emit('input');
    username.value = name;
    password.value = 'fixture';
    await app.doLogin();
    assert.equal(document.activeElement, field);
    assert.equal(field.attrs['aria-invalid'], 'true');
    assert.equal(password.value, '');
  }
  message = '连接超时';
  password.value = 'fixture';
  await app.doLogin();
  assert.equal(password.attrs['aria-invalid'], undefined);
  assert.match(error.textContent, /重新输入密码/);
  error.querySelector('button').emit('click');
  assert.equal(calls.at(-1)[1].prefill.loginSite, server.value);
});

test('edited login site requires explicit confirmation and excludes logs', async () => {
  const { app, body, calls } = await page('settings');
  await app.feedbackDialog({ kind: 'error', category: 'login', loginSite: 'https://b.test' });
  const dialog = body.querySelector('.feedback');
  dialog.querySelector('textarea').value = 'fixture';
  const send = dialog.all().find(el => el.textContent === '发送');
  send.emit('click');
  assert.ok(!calls.some(([m]) => m === 'submit_report'));
  assert.match(dialog.textContent, /https:\/\/b.test/);
  dialog.all().find(el => el.type === 'checkbox').checked = true;
  send.emit('click');
  const p = calls.find(([m]) => m === 'submit_report')[1];
  assert.equal(p.loginSite, 'https://b.test');
  assert.ok(p.confirmed && !p.includeLogs);
  await flush();
});

test('retry is a real page and scrolling resets only on changed notice content', async () => {
  const { shared } = await page('');
  const slot = shared.noticeSlot(), inner = slot.firstElementChild;
  const q = new shared.NoticeQueue(() => {});
  const view = { notices: [{ id: 'a', priority: 1, text: 'first' }, { id: 'b', priority: 2, text: 'second' }] };
  function draw() {
    const list = q.items(view, '', { readError: '刷新失败' });
    shared.renderNoticeSlot(slot, list, q.page, {});
    return list[q.page].id;
  }
  assert.equal(draw(), 'retry');
  q.next();
  assert.equal(draw(), 'a');
  inner.scrollTop = 180;
  draw();
  assert.equal(inner.scrollTop, 180);
  view.notices[0].text = 'replacement';
  draw();
  assert.equal(inner.scrollTop, 0);
  q.next();
  assert.equal(draw(), 'b');
});

test('reopening settings requests a fresh inventory and ignores an obsolete probe', async () => {
  const probes = [];
  const { app, emit } = await page('settings', m => {
    if (m === 'probe_components') return new Promise(resolve => probes.push(resolve));
  });
  app.setTab('env');
  for (const event of ['ui:shown', 'ui:hidden', 'ui:shown']) emit(event, { window: 'settings' });
  assert.equal(probes.length, 2);
  const result = version => ({ inventoryAt: '2026-01-01T01:00:00Z', components: [{ title: 'CLI', version }] });
  probes[1](result('new'));
  await flush();
  probes[0](result('old'));
  await flush();
  assert.match(app.componentsCard.textContent, /new/);
  assert.doesNotMatch(app.componentsCard.textContent, /old/);
});

test('dedicated directory conflict keeps the selected path and the original version', async () => {
  const home = '/fixture/path';
  const { app, body, calls } = await page('settings', m => {
    if (m === 'get_snapshot') return snap(1, { view: { lifecycle: {}, homeItems: [{ path: home }] } });
    if (m === 'update_preferences_if_match') throw Error('操作冲突');
  });
  app.setTab('env');
  const pending = app.changeDedicated(app.session.snap, home, true);
  body.querySelector('.modal').all().find(n => n.tagName === 'BUTTON' && n.textContent === '授权').emit('click');
  await pending;
  assert.deepEqual(calls.find(([m]) => m === 'update_preferences_if_match')[1],
    { expectedVersion: 'h1', usageDedicatedHomes: [home] });
  assert.match(app.homesCard.textContent, /重新核对/);
});

test('exclusive quota preference defaults on and remembers the local choice under the master switch', async () => {
  const state = (version, config, userKind = 'exclusive') => snap(version, { enrolled: true, connectionState: 'online',
    config: { notifyExpiry: true, ...config }, view: { userKind, lifecycle: {}, exclusiveAccounts: [] } });
  const { app, body, calls, emit } = await page('settings', (method, params) => {
    if (method === 'get_snapshot') return state(1);
    if (method === 'get_desktop_state') return { preferencesWritable: true };
    if (method === 'update_preferences') return state(2, params);
  });
  app.setTab('general');
  const control = body.all().find(n => n.dataset.fkey === 'pref:quota');
  const row = body.all().find(n => n.names.has('setting-row') && n.contains(control));
  assert.equal(row.hidden, false);
  assert.equal(control.getAttribute('aria-checked'), 'true');
  assert.equal(control.disabled, false);
  control.emit('click', { stopPropagation() {} });
  await flush();
  assert.deepEqual(calls.filter(([m]) => m === 'update_preferences'), [['update_preferences', { quotaRemindersOff: true }]]);
  assert.equal(control.getAttribute('aria-checked'), 'false');
  emit('core:push', { event: 'snapshot', data: state(3, { notifyExpiry: false, quotaRemindersOff: true }) });
  assert.equal(control.disabled, true);
  assert.equal(control.getAttribute('aria-checked'), 'false');
  emit('core:push', { event: 'snapshot', data: state(4, {}, 'pool') });
  assert.equal(row.hidden, true);
});

test('settings distinguish notification states and show global versus removable queue counts', async () => {
  const { app } = await page('settings', m => {
    if (m === 'get_report_outbox') return { used: 20, queued: [], recent: [{ clientReportId: 'item', status: 'rejected', at: 1 }], recoverable: ['item'] };
  });
  app.setTab('general');
  await flush();
  assert.match(app.outbox.textContent, /20 \/ 20.*可清理 0/);
  assert.match(app.outbox.textContent, /重发崩溃报告/);
  const show = (notifyExpiry, notificationStatus) => {
    app.session.snap.config.notifyExpiry = notifyExpiry;
    app.session.desktop = { notificationStatus };
    app.setTab('general');
    return app.expiryDesc.textContent;
  };
  for (const [status, text] of [['disabled', /系统已关闭/], ['denied', /系统设置中允许/], ['not_authorized', /尚未授权/],
    ['unavailable', /不可用/], ['delivery_failed', /投递失败/]]) {
    assert.match(show(true, status), text);
    assert.equal(show(false, status), '', 'nobody has asked for notifications');
  }
  for (const status of ['authorized', 'available', 'unknown']) assert.equal(show(true, status), '');
});

test('the account in use cannot be chosen again and is not greyed out', async () => {
  const { shared } = await page('');
  const item = { id: 'a', source: 'cloud', title: '账号', isActive: true };
  const classes = row => [...row.names].join(' ');
  const row = shared.accountRow(item, { mode: 'popover' });
  assert.ok(row.disabled);
  assert.match(classes(row), /is-active/);
  assert.doesNotMatch(classes(row), /is-disabled|is-clickable/);
  assert.match(classes(shared.accountRow(item, { mode: 'popover', disabled: true })), /is-disabled/);
});

test('the login window shows the address only when it is needed', async () => {
  let message = '账号或密码错误';
  const fresh = await page('login', m => { if (m === 'login_at_server') throw Error(message); });
  const { username, password, server, address } = fresh.ids;
  const attempt = async () => {
    username.value = 'demo'; password.value = 'fixture';
    await fresh.app.doLogin();
  };
  assert.equal(address.hidden, true);
  await attempt();
  assert.equal(address.hidden, true, 'a wrong password has nothing to do with it');
  message = '无法连接服务器';
  await attempt();
  assert.equal(address.hidden, false, 'a wrong address looks like this');
  server.value = 'http://wrong.test'; server.emit('input');
  await attempt();
  assert.equal(document.activeElement, server);

  const unset = await page('login', m => m === 'get_snapshot' ? snap(1, { serverUrl: '', serverSource: 'unset' }) : {});
  assert.equal(unset.ids.address.hidden, false);
  unset.emit('ui:shown', { window: 'login' });
  assert.equal(document.activeElement, unset.ids.server);

  const bound = await page('login', m => m === 'get_snapshot' ? snap(1, { serverUrl: '', serverEditable: false }) : {});
  assert.equal(bound.ids.address.hidden, true, 'it cannot be changed here');
  assert.match(bound.ids.source.textContent, /未配置站点/);
  const doubtful = await page('login', m => m === 'get_snapshot' ? snap(1, { serverSource: 'unconfirmed' }) : {});
  assert.equal(doubtful.ids.address.hidden, false, 'an address in doubt has to be seen');
});

test('escape closes the login window, and only the way to register follows its button', async () => {
  const { calls } = await page('login');
  document.emit('keydown', { key: 'Escape', target: {} });
  assert.ok(calls.some(([method, params]) => method === 'close_window' && params.window === 'login'));
  assert.match(source('login.html'), /id="submit"[^>]*>登录<\/button>\s*<button [^>]*id="mode"[^>]* hidden><\/button>\s*<\/form>\s*<\/main>/);
});

test('the rows about starting by itself speak up only when something is wrong', async () => {
  const { app } = await page('settings');
  const texts = desktop => {
    app.session.desktop = { launchAtLoginSupported: true, ...desktop };
    app.setTab('general');
    return [app.launchDesc.textContent, app.bgDesc.textContent];
  };
  const background = { supported: true, enabled: true, connected: true, systemStatus: 'enabled', statusText: '后台已运行' };
  for (const launchAtLoginStatus of ['enabled', 'disabled', 'notRegistered']) assert.deepEqual(texts({ launchAtLoginStatus, background }), ['', '']);
  assert.equal(texts({ launchAtLoginStatus: 'enabled', background: { ...background, enabled: false, connected: false, systemStatus: 'notRegistered', statusText: '后台未开启' } })[1], '');
  assert.match(texts({ launchAtLoginStatus: 'requiresApproval', background })[0], /等待系统批准/);
  assert.match(texts({ background })[0], /读取失败/);
  assert.match(texts({ launchAtLoginStatus: 'new state', background })[0], /待核实/);
  for (const [change, text] of [[{ connected: false, statusText: '正在连接后台…' }, /正在连接/], [{ enabled: false, statusText: '托管已停用，请检查系统设置' }, /已停用/],
    [{ systemStatus: 'requiresApproval', statusText: '待系统批准' }, /待系统批准/], [{ restoreFailed: true }, /没有启动/],
    [{ outdated: true, statusText: '退出 ChatGPT 后会完成后台更新' }, /退出 ChatGPT/]]) {
    assert.match(texts({ launchAtLoginStatus: 'enabled', background: { ...background, ...change } })[1], text);
  }
});

test('the panel speaks about an update only while there is something to see or to do', async () => {
  const { shared } = await page('');
  const line = (u, told) => { const l = shared.updateLine({ canSelfUpdate: true, ...u }, told); return l && [l.text, l.act]; };
  assert.equal(line({ phase: 'latest' }), null);
  assert.equal(line({ phase: 'available', available: true, required: true, title: '新版本 v0.7.2' }), null, 'it begins by itself');
  assert.deepEqual(line({ phase: 'downloading', stageText: '下载中 40%', locked: true }), ['下载中 40%', undefined]);
  assert.deepEqual(line({ phase: 'failed', available: true, error: 'x' }), ['更新失败', 'retry']);
  assert.deepEqual(line({ phase: 'failed', available: true, locked: true, lockText: '需要更新才能继续使用' }), ['需要更新才能继续使用', 'retry']);
  assert.deepEqual(line({ phase: 'available', available: true, canSelfUpdate: false, title: '新版本 v0.7.2' }), ['新版本 v0.7.2', 'details']);
  const undone = { phase: 'undone', available: true, canSelfUpdate: false, outcome: 'v0.7.2 打不开，已换回 v0.7.1', outcomeTone: 'warning' };
  assert.deepEqual(line(undone), [undone.outcome, undefined]);
  assert.equal(line(undone, true), null, 'told once');
  assert.equal(shared.updateLine({ outcome: '已更新到 v0.7.2', outcomeTone: 'success' }).bad, false);
});

test('an outcome is told until the panel closes', async () => {
  const { app, ids, emit } = await page('popover');
  emit('core:push', { event: 'update_state', data: { phase: 'latest', outcome: '已更新到 v0.7.2', outcomeTone: 'success' } });
  await flush();
  assert.match(ids.update.textContent, /已更新到 v0\.7\.2/);
  emit('ui:hidden', { window: 'popover' });
  await flush();
  assert.equal(ids.update.hidden, true);
  assert.equal(app.S.outcomeTold, true);
});

test('the settings mark a test release and offer what helps', async () => {
  const { app, body } = await page('settings');
  const show = u => {
    app.session.update = { currentLabel: 'v0.7.2（构建 720）', canSelfUpdate: true, ...u };
    app.setTab('general');
    const has = key => !!body.querySelector(`[data-fkey="${key}"]`);
    return { text: body.textContent, retry: has('upd:retry'), download: has('upd:download') };
  };
  assert.match(show({ phase: 'latest', beta: true }).text, /测试版/);
  assert.doesNotMatch(show({ phase: 'latest' }).text, /测试版/);
  const locked = show({ phase: 'failed', available: true, locked: true, lockText: '需要更新才能继续使用', error: '网络连接失败', downloadUrl: 'https://example.test/x' });
  assert.match(locked.text, /需要更新才能继续使用.*网络连接失败/);
  assert.ok(locked.retry && locked.download);
  const failed = show({ phase: 'failed', available: true, title: '新版本 v0.7.3', error: '网络连接失败', downloadUrl: 'https://example.test/x' });
  assert.ok(failed.retry && failed.download);
  const undone = show({ phase: 'undone', available: true, canSelfUpdate: false, title: 'v0.7.3 打不开，已换回 v0.7.2', downloadUrl: 'https://example.test/x' });
  assert.match(undone.text, /已换回/);
  assert.ok(!undone.retry && !undone.download);
});

test('a lost pointer release cannot strand a queued redraw', async () => {
  const { shared } = await page();
  let draws = 0;
  const draw = () => draws++;
  const press = { target: { closest: () => ({}) }, button: 0, pointerId: 1 };
  for (const [name, event] of [['pointermove', { buttons: 0 }], ['pointerdown', {}], ['visibilitychange', {}]]) {
    document.emit('pointerdown', press);
    assert.ok(shared.pressing(draw));
    document.emit(name, event);
    await new Promise(resolve => setTimeout(resolve, 5));
    assert.equal(shared.pressing(draw), false, name);
  }
  assert.equal(draws, 3);
});

test('an open window expires IP details without a push or a successful refresh', async t => {
  t.mock.timers.enable({ apis: ['setTimeout', 'Date'], now: 10000 });
  const { shared } = await page('', () => new Promise(() => {}));
  const session = shared.createSession(() => {});
  const state = rev => snap(rev, { addressUntil: 11000, enrolled: true, view: {
    address: { place: 'here' }, pause: { rule: 'region' }, secretsPaused: true, statusText: '已暂停',
    notices: [{ id: 'ip_pause' }, { id: 'lifecycle_conflict' }],
  } });
  session.take(state(1));
  assert.ok(session.view.pause);
  t.mock.timers.tick(1001);
  for (const cached of [false, true]) {
    if (cached) session.take({ ...state(2), cached: true });
    assert.equal(session.view.address, undefined);
    assert.equal(session.view.pause, undefined);
    assert.notEqual(session.view.statusText, '已暂停');
    assert.deepEqual(session.view.notices.map(n => n.id), ['lifecycle_conflict']);
    assert.equal(session.view.secretsPaused, true);
  }
});

const missing = { wanted: true, percent: 0 };
const running = { wanted: true, phase: 'downloading', title: '正在下载 ChatGPT', text: '230 / 604 MB · 约 6 分钟', percent: 38 };
const card = { id: 'a', email: 'a@example.test', status: 'assigned', planType: 'plus', quota: [], endsAt: new Date(Date.now() + 864e6).toISOString() };
const exclusiveUser = (extra) => snap(2, { enrolled: true, view: { lifecycle: {}, userKind: 'exclusive', switcherItems: [], primaryActions: [], exclusiveAccounts: [card], ...extra } });
const variant = (n) => ['primary', 'secondary', 'ghost'].find(v => n?.names.has('btn--' + v));
// This DOM only marks what was removed.
const shown = p => p.ids.card.children.filter(n => !n.removed);
const text = p => shown(p).map(n => n.textContent).join('');

test('ChatGPT is offered first while it is missing, signing in stays possible', async () => {
  const p = await page('popover');
  const key = k => shown(p).flatMap(n => n.all()).find(n => n.dataset.fkey === k);
  const say = data => p.emit('core:push', { event: 'install_state', data });
  p.emit('core:push', { event: 'snapshot', data: exclusiveUser() });
  assert.equal(key('install:start'), undefined, 'nobody knows yet');
  say(missing);
  assert.equal(key('install:start').textContent, '安装 ChatGPT');
  assert.deepEqual([variant(key('install:start')), variant(key('xc:login'))], ['primary', 'secondary']);
  assert.ok(!key('xc:login').disabled);
  assert.ok(!p.calls.some(([m]) => m === 'install_chatgpt'), 'nothing begins by itself');
  key('install:start').emit('click');
  await flush();
  assert.deepEqual(p.calls.filter(([m]) => m === 'install_chatgpt').map(([, a]) => a), [{ action: 'start' }]);

  say(running);
  assert.match(text(p), /正在下载 ChatGPT38%230 \/ 604 MB/);
  key('install:cancel').emit('click');
  await flush();
  assert.deepEqual(p.calls.at(-1), ['install_chatgpt', { action: 'cancel' }]);

  say({ wanted: true, phase: 'failed', title: '下载断了', text: '已下载 230 MB，会接着下。', retry: '继续下载', other: '用浏览器下载', percent: 0 });
  assert.equal(key('install:start').textContent, '继续下载');
  key('install:elsewhere').emit('click');
  await flush();
  assert.deepEqual(p.calls.at(-1), ['install_chatgpt', { action: 'elsewhere' }]);

  say({ phase: 'done', title: 'ChatGPT 已装好', percent: 0 });
  assert.match(text(p), /ChatGPT 已装好/);
  assert.equal(variant(key('xc:login')), 'primary');
  say({ percent: 0 });
  assert.doesNotMatch(text(p), /ChatGPT/);
});

test('a computer that is signed in gets ChatGPT as well', async () => {
  const p = await page('popover');
  const key = k => shown(p).flatMap(n => n.all()).find(n => n.dataset.fkey === k);
  p.emit('core:push', { event: 'snapshot', data: exclusiveUser({ installedEmail: card.email }) });
  p.emit('core:push', { event: 'install_state', data: missing });
  assert.equal(variant(key('install:start')), 'primary');
  assert.equal(key('xc:login').textContent, '退出本机登录');
  p.emit('core:push', { event: 'install_state', data: { phase: 'done', title: 'ChatGPT 已装好', percent: 0 } });
  assert.equal(key('install:open').textContent, '打开 ChatGPT');
});

test('a pause does not hide an installation that runs', async () => {
  const p = await page('popover');
  const key = k => shown(p).flatMap(n => n.all()).find(n => n.dataset.fkey === k);
  p.emit('core:push', { event: 'snapshot', data: exclusiveUser({ pause: { rule: 'region', text: 'x' } }) });
  p.emit('core:push', { event: 'install_state', data: missing });
  assert.equal(key('install:start'), undefined, 'nothing new is offered');
  p.emit('core:push', { event: 'install_state', data: running });
  assert.match(text(p), /正在下载 ChatGPT38%/);
  assert.ok(key('install:cancel'));
});

test('a pause takes the place of a sign-in that failed before', async () => {
  const p = await page('popover');
  p.emit('core:push', { event: 'card_signin', data: { id: 'a', phase: 'failed', error: '没有登录成功' } });
  p.emit('core:push', { event: 'snapshot', data: exclusiveUser() });
  assert.match(text(p), /没有登录成功/);
  p.emit('core:push', { event: 'snapshot', data: { ...exclusiveUser({ pause: { rule: 'region', text: 'x' } }), hostRevision: 3 } });
  assert.doesNotMatch(text(p), /没有登录成功/, 'one of the two is enough');
  p.emit('core:push', { event: 'snapshot', data: { ...exclusiveUser(), hostRevision: 4 } });
  assert.match(text(p), /没有登录成功/, 'and it is still to be answered');
});

test('a failed click says why and can be repeated', async () => {
  const p = await page('popover', m => { if (m === 'install_chatgpt') throw new Error('无法打开浏览器'); });
  p.emit('core:push', { event: 'snapshot', data: exclusiveUser() });
  p.emit('core:push', { event: 'install_state', data: missing });
  const start = () => shown(p).flatMap(n => n.all()).find(n => n.dataset.fkey === 'install:start');
  start().emit('click');
  await flush();
  assert.match(p.body.textContent, /无法打开浏览器/);
  assert.ok(!start().disabled);
});

test('the environment page installs ChatGPT and looks again afterwards', async () => {
  const rows = state => ({ components: [{ id: 'desktop_app', title: 'ChatGPT 桌面端', state, stateText: state === 'ok' ? '已安装' : '未检测到' },
    { id: 'codex_cli', title: 'Codex CLI', state: 'missing', stateText: '未检测到' }], inventoryAt: new Date().toISOString() });
  let state = 'missing', probes = 0;
  const p = await page('settings', m => m === 'probe_components' ? (probes++, rows(state)) : undefined);
  const { app } = p;
  p.emit('core:push', { event: 'snapshot', data: exclusiveUser() });
  p.emit('core:push', { event: 'install_state', data: { ...missing, wanted: false } });
  app.setTab('env');
  p.emit('ui:shown', { window: 'settings' });
  await flush();
  const buttons = () => app.componentsCard.all().filter(n => n.dataset.fkey?.startsWith('install:'));
  assert.deepEqual(buttons().map(b => b.textContent), ['安装'], 'only for ChatGPT, also if another Codex is there');
  p.emit('core:push', { event: 'install_state', data: running });
  assert.match(app.componentsCard.textContent, /正在下载 ChatGPT38%/);
  assert.deepEqual(buttons().map(b => b.textContent), ['取消'], 'there may be no account and so no other place for it');
  p.emit('core:push', { event: 'install_state', data: { wanted: true, phase: 'waiting', title: '正在安装 ChatGPT', text: '请打开浏览器下载的 ChatGPT Installer', other: '打开微软商店', percent: 0 } });
  assert.match(app.componentsCard.textContent, /请打开浏览器下载的/);
  assert.deepEqual(buttons().map(b => b.textContent), ['取消', '打开微软商店']);
  state = 'ok';
  const before = probes;
  p.emit('core:push', { event: 'install_state', data: { phase: 'done', title: 'ChatGPT 已装好', percent: 0 } });
  await flush();
  assert.equal(probes, before + 1);
  assert.match(app.componentsCard.textContent, /已安装/);
  assert.equal(buttons().length, 0);
});

test('the environment page installs the Codex command line, and only there', async () => {
  let state = 'missing', probes = 0;
  const rows = () => ({ components: [{ id: 'codex_cli', title: 'Codex CLI', state, stateText: { ok: '已安装', missing: '未检测到', warn: '探测失败' }[state] },
    { id: 'desktop_app', title: 'ChatGPT 桌面端', state: 'ok', stateText: '已安装' }], inventoryAt: new Date().toISOString() });
  const p = await page('settings', m => m === 'probe_components' ? (probes++, rows()) : undefined);
  const { app } = p;
  const say = data => p.emit('core:push', { event: 'codex_state', data });
  const buttons = () => app.componentsCard.all().filter(n => /^(codex|install):/.test(n.dataset.fkey || ''));
  p.emit('core:push', { event: 'snapshot', data: exclusiveUser() });
  p.emit('core:push', { event: 'install_state', data: { percent: 0 } });
  say({ wanted: true, percent: 0 });
  app.setTab('env');
  p.emit('ui:shown', { window: 'settings' });
  await flush();
  assert.deepEqual(buttons().map(b => [b.dataset.fkey, b.textContent]), [['codex:start', '安装']]);
  buttons()[0].emit('click');
  await flush();
  assert.deepEqual(p.calls.at(-1), ['install_codex', { action: 'start' }]);
  say({ phase: 'downloading', title: '正在下载 Codex CLI', text: '88 / 177 MB', percent: 50 });
  assert.match(app.componentsCard.textContent, /正在下载 Codex CLI50%88 \/ 177 MB/);
  assert.deepEqual(buttons().map(b => b.textContent), ['取消']);
  say({ phase: 'failed', title: '下载断了', retry: '继续下载', other: '打开官方说明', percent: 0 });
  assert.deepEqual(buttons().map(b => b.textContent), ['继续下载', '打开官方说明']);
  // The page looks again before it says anything, and offers nothing meanwhile.
  const before = probes;
  say({ phase: 'done', title: 'Codex CLI 已装好', percent: 0 });
  assert.equal(buttons().length, 0);
  state = 'ok';
  p.emit('ui:shown', { window: 'settings' });
  await flush();
  assert.ok(probes > before);
  assert.match(app.componentsCard.textContent, /已安装/);
  // One that is there and does not answer is not installed a second time.
  state = 'warn';
  say({ percent: 0 });
  await flush();
  assert.match(app.componentsCard.textContent, /探测失败/);
  assert.equal(buttons().length, 0);

  const pop = await page('popover');
  pop.emit('core:push', { event: 'snapshot', data: exclusiveUser() });
  pop.emit('core:push', { event: 'codex_state', data: { wanted: true, percent: 0 } });
  assert.doesNotMatch(text(pop), /Codex/, 'nobody is asked in the panel');
});

function withAnnouncement(revision) {
  const now = Date.now();
  return snap(revision, { enrolled: true, config: { deviceId: 'dev' }, bulletins: {
    sentAt: now, until: now + 30000, serverTime: new Date(now).toISOString(),
    hasAnnouncements: true, announcementsVersion: 'v1',
    banners: [{ kind: 'announcement', id: 'ann_' + 'a'.repeat(24), revision: 3, level: 'normal', text: '维护',
      action: 'detail', dismissible: true, expiresAt: new Date(now + 60000).toISOString() }],
  } });
}

test('a detail arriving after switching users is never displayed or acknowledged', async () => {
  let resolve;
  const { emit, calls, body, shared } = await page('settings', m => {
    if (m === 'get_snapshot') return withAnnouncement(1);
    if (m === 'announcements') return new Promise(done => { resolve = done; });
  });
  const button = body.querySelector('.announcement');
  button.emit('click');
  assert.ok(shared.modalOpen());
  emit('core:push', { event: 'snapshot', data: snap(2, { enrolled: true, config: { deviceId: 'other' } }) });
  resolve({ items: [{ id: 'ann_' + 'a'.repeat(24), title: 'old content', revision: 3 }] });
  await flush();
  assert.equal(shared.modalOpen(), false);
  assert.ok(!body.textContent.includes('old content'));
  assert.equal(calls.some(([m]) => m === 'announcement_read'), false);
  assert.equal(body.querySelector('.bulletins').hidden, true);
});

test('the tray navigates to details without marking read, dismiss sends just one receipt', async () => {
  const { emit, calls, body } = await page('popover', m => m === 'get_snapshot' ? withAnnouncement(1) : undefined);
  body.querySelector('.announcement').emit('click');
  assert.equal(calls.find(([m]) => m === 'open_window')[1].section, 'announcement:ann_' + 'a'.repeat(24));
  assert.equal(calls.some(([m]) => m === 'announcement_read'), false);
  const dismiss = body.querySelector('.bulletin-dismiss');
  dismiss.emit('click');
  dismiss.emit('click');
  assert.deepEqual(calls.filter(([m]) => m === 'announcement_read'), [
    ['announcement_read', { deviceId: 'dev', version: 'v1', id: 'ann_' + 'a'.repeat(24), revision: 3 }],
  ]);
  window.emit('offline');
  assert.equal(body.querySelector('.bulletins').hidden, true);
  emit('ui:hidden', { window: 'popover' });
});

test('a tray link into a new settings window waits for reveal before reading', async () => {
  const notice = withAnnouncement(1);
  const id = notice.bulletins.banners[0].id;
  const { emit, calls, body, app } = await page('settings', m => {
    if (m === 'get_snapshot') return notice;
    if (m === 'announcements') return { items: [{ id, revision: 3, title: '维护', body: '今晚', link: 'http://localhost', startsAt: notice.bulletins.serverTime }] };
  });
  app.setTab('accounts', 'announcement:' + id);
  await flush();
  assert.equal(calls.some(([m]) => m === 'announcements'), false);
  emit('ui:shown', { window: 'settings' });
  await flush();
  assert.equal(body.querySelector('.bulletin-body').textContent, '今晚');
  assert.equal(body.querySelector('.bulletin-link'), undefined);
  assert.equal(calls.filter(([m]) => m === 'announcement_read').length, 1);
  emit('ui:hidden', { window: 'settings' });
});

test('a temporary lapse hides the bar, but only confirmed withdrawal closes the page', async () => {
  const notice = withAnnouncement(1);
  const id = notice.bulletins.banners[0].id;
  let withdrawn = false;
  const { emit, calls, body, shared } = await page('settings', m => {
    if (m === 'get_snapshot') return notice;
    if (m === 'announcements') return withdrawn ? { changed: true } : { items: [{ id, revision: 3, body: '照常阅读' }] };
  });
  const push = data => emit('core:push', { event: 'snapshot', data });
  body.querySelector('.announcement').emit('click');
  await flush();
  const expired = withAnnouncement(2);
  expired.bulletins.until = Date.now() - 1;
  push(expired);
  assert.equal(body.querySelector('.bulletins').hidden, true);
  push({ ...withAnnouncement(3), bulletins: undefined });
  assert.ok(shared.modalOpen());
  const edited = withAnnouncement(4);
  edited.bulletins.announcementsVersion = 'v2';
  push(edited);
  await flush();
  assert.equal(body.querySelector('.bulletin-body').textContent, '照常阅读');
  assert.equal(calls.filter(([m]) => m === 'announcement_read').length, 1);
  withdrawn = true;
  push(withAnnouncement(5));
  await flush();
  assert.equal(shared.modalOpen(), false);
  push(snap(6));
});

test('a tray link and quit replace a reading dialog', async () => {
  let notice = withAnnouncement(1);
  const { emit, body, shared, calls } = await page('settings', (m, p) => {
    if (m === 'get_snapshot') return notice;
    if (m === 'get_quit_options') return new Promise(() => {});
    if (m === 'announcements') return { items: [{ id: p.id, revision: 3, title: p.id }] };
  });
  emit('ui:shown', { window: 'settings' });
  body.querySelector('.announcement').emit('click');
  await flush();
  const other = withAnnouncement(2);
  const id = other.bulletins.banners[0].id = 'ann_' + 'b'.repeat(24);
  notice = other; // the tray got it before the settings window did
  emit('ui:navigate', { window: 'settings', tab: 'accounts', section: 'announcement:' + id });
  await flush();
  assert.equal(calls.filter(([m]) => m === 'announcements').at(-1)[1].id, id);
  emit('quit_requested', { window: 'settings' });
  assert.equal(shared.modalOpen(), false);
  assert.equal(calls.filter(([m]) => m === 'get_quit_options').length, 1);
  emit('core:push', { event: 'snapshot', data: snap(3) });
});

test('a tray keeps its valid layout while hidden and exposes the remaining count', async () => {
  const notice = withAnnouncement(1);
  notice.bulletins.moreAnnouncements = 2;
  const { emit, body } = await page('popover', m => m === 'get_snapshot' ? notice : undefined);
  const root = body.querySelector('.bulletins');
  const row = root.querySelector('.announcement');
  assert.match(root.querySelector('.bulletin-more').getAttribute('aria-label'), /2 条/);
  emit('ui:hidden', { window: 'popover' });
  assert.equal(root.hidden, false);
  emit('ui:shown', { window: 'popover' });
  await flush();
  assert.equal(root.querySelector('.announcement'), row);
  emit('core:push', { event: 'snapshot', data: snap(2) });
  assert.equal(root.hidden, true);
});

test('a confirmation still blocks tray navigation and quit', async () => {
  const { emit, shared, calls } = await page('settings');
  const modal = shared.openModal({ role: 'dialog', labelledby: 'confirm', onCancel: () => assert.fail('discarded confirmation') });
  emit('ui:navigate', { window: 'settings', tab: 'accounts', section: 'announcements' });
  emit('quit_requested', { window: 'settings' });
  assert.ok(shared.modalOpen());
  assert.ok(!calls.some(([m]) => m === 'get_quit_options' || m === 'announcements'));
  modal.close();
});

test('a withdrawn item reports a change on initial open', async () => {
  const { body, emit } = await page('settings', m => {
    if (m === 'get_snapshot') return withAnnouncement(1);
    if (m === 'announcements') return { changed: true };
  });
  body.querySelector('.announcement').emit('click');
  await flush();
  assert.match(body.querySelector('.bulletin-scroll').textContent, /公告已变化/);
  emit('core:push', { event: 'snapshot', data: snap(2) });
});

test('checkup keeps a result across connectivity, address and status changes, closes on account change', async () => {
  const p = await checkupWindow(m => m === 'checkup' ? { site: 'ok', cloud: { result: 'rejected' } } : undefined);
  const exam = p.body.querySelector('.exam');
  const push = data => p.emit('core:push', { event: 'snapshot', data });
  push(snap(2, { address: { place: 'A' } }));
  push(snap(3, { address: {}, grant: { generation: 3 }, view: { lifecycle: { desktopPhase: 'waiting_install' } } }));
  push(snap(4, { address: { place: 'B' } }));
  window.emit('offline');
  assert.ok(!exam.removed);
  push(snap(5, { activeAccount: { source: 'cloud', id: 'b' } }));
  await flush();
  assert.ok(exam.removed);
  assert.match(p.body.textContent, /账号已变化/);
});

test('checkup follows the account across grant renewal and a transient install', async () => {
  const snapshot = (revision, accountId, activeAccount) => snap(revision, {
    grant: { accountId, generation: revision, grantId: 'grant-' + revision }, activeAccount,
  });
  const p = await checkupWindow(m => {
    if (m === 'get_snapshot') return snapshot(1, 'a', { source: 'cloud', id: 'grant-1' });
    if (m === 'checkup') return { site: 'ok', cloud: { result: 'rejected' } };
  });
  const exam = p.body.querySelector('.exam');
  const push = data => p.emit('core:push', { event: 'snapshot', data });
  push(snapshot(2, 'a', { source: 'none' }));
  push(snapshot(3, 'a', { source: 'cloud', id: 'grant-3' }));
  assert.ok(!exam.removed);
  push(snapshot(4, 'b', { source: 'cloud', id: 'grant-4' }));
  await flush();
  assert.ok(exam.removed);
});

test('checkup ignores a temporarily empty address during a probe', async () => {
  let resolve;
  const p = await checkupWindow(m => m === 'checkup' ? new Promise(done => { resolve = done; }) : undefined);
  const exam = p.body.querySelector('.exam');
  for (const [i, place] of ['A', '', 'A'].entries()) p.emit('core:push', { event:'snapshot', data:snap(i + 2, { address: { place } }) });
  assert.ok(!exam.removed);
  p.emit('core:push', { event:'snapshot', data:snap(5, { address: { place: 'B' } }) });
  assert.ok(exam.removed);
  resolve({});
  await flush();
});

test('checkup opens the built-in official status page, never an address from the server', async () => {
  const openaiStatus = { source: 'official', scope: 'codex', components: ['desktop'], level: 'outage',
    url: 'https://example.test/', expiresAt: new Date(Date.now() + 60000).toISOString() };
  const p = await checkupWindow(m => m === 'checkup' ? { site: 'ok', cloud: { result: 'ok', serverTime: new Date().toISOString(), openaiStatus } } : undefined);
  const button = p.body.querySelector('.exam-primary');
  assert.match(button.textContent, /看官方页面/);
  button.emit('click');
  assert.deepEqual(p.calls.filter(([m]) => m === 'open_external'), [['open_external', { target: 'openai_status' }]]);
});

test('failed checkup preview can retry with either report button', async () => {
  for (const primary of [true, false]) {
    let attempts = 0;
    const p = await checkupWindow((m, args) => {
      if (m === 'checkup') return { site: 'ok', cloud: { result: primary ? 'rejected' : 'revoked' } };
      if (m === 'preview_report') {
        if (!attempts++) throw new Error('PRIVATE');
        return { clientReportId:'preview', anonymous:false, destination:'https://example.test', title:args.title, description:args.description };
      }
    });
    const exam = p.body.querySelector('.exam');
    for (let i = 0; i < 2; i++) {
      exam.querySelector(primary ? '.exam-primary' : '.exam-report').emit('click');
      await flush();
      if (!i) assert.match(exam.textContent, /无法预览/);
    }
    assert.ok(p.body.querySelector('.exam-preview'));
    assert.doesNotMatch(exam.textContent, /无法预览/);
    assert.equal(attempts, 2);
  }
});
