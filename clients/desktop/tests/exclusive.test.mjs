import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import { afterEach, beforeEach, test } from 'node:test';

class Element {
  dataset = {};
  style = { setProperty() {} };
  attrs = {};
  children = [];
  names = new Set();
  classList = { add: (n) => this.names.add(n), remove: (n) => this.names.delete(n), toggle: (n, on) => (on ? this.names.add(n) : this.names.delete(n)) };
  constructor(tag) { this.tag = tag; }
  setAttribute(k, v) { this.attrs[k] = v; }
  getAttribute(k) { return this.attrs[k]; }
  hasAttribute(k) { return k in this.attrs; }
  removeAttribute(k) { delete this.attrs[k]; }
  addEventListener(k, fn) { this[k] = fn; }
  replaceChildren(...nodes) { this.children = nodes; }
  remove() {}
  append(...nodes) { this.children.push(...nodes); }
  set textContent(v) { this.children = [v]; }
  get text() { return this.children.map(n => n.text ?? n).join(''); }
  all() { return [this, ...this.children.flatMap(n => n instanceof Element ? n.all() : [])]; }
}
const listeners = {};
const listen = (k, fn) => { listeners[k] = fn; };
globalThis.Node = Element;
let focused = true;
globalThis.document = { documentElement: new Element('html'), createElement: tag => new Element(tag), hidden: false, hasFocus: () => focused,
  addEventListener: listen, createElementNS: (_, tag) => new Element(tag), createTextNode: value => ({ text: value }) };
let calls = [], reply, clip, ttl;
globalThis.window = { attachErrorLog() {}, addEventListener: listen, Events: { On() {} }, Clipboard: { async SetText(t) { clip = t; } },
  Call: { ByName: async (_, method, params) => { if (method === 'copy_secret') { clip = params.text; ttl = params.ttlMs; return {}; }
    calls.push([method, params]); return reply(method, params); } } };
const load = async (name, edit) => 'data:text/javascript;base64,' +
  Buffer.from(edit(await readFile(new URL('../frontend/' + name, import.meta.url), 'utf8'))).toString('base64');
const ui = await load('ui.js', s => s
  .replace("import { Call, Clipboard, Events } from '/wails/runtime.js';", 'const {Call, Clipboard, Events} = window;')
  .replace("'./motion.js'", JSON.stringify(new URL('../../../web/motion.js', import.meta.url).href))
  .replace("export { NoticeQueue } from './notices.js';", ''));
const { stampSnapshot } = await import(ui);
const { cardsInService, createAutoSwitch, createExclusiveCard, exclusiveExhausted, termLeft } = await import(await load('exclusive.js', s => s.replace("'./ui.js'", JSON.stringify(ui))));

const HOUR = 3600000, DAY = 24 * HOUR;
const at = ms => new Date(Date.now() + ms).toISOString();
const plus = () => ({ id: 'a', email: 'a@example.test', status: 'assigned', planType: 'plus', isCurrent: true, endsAt: at(18 * DAY - HOUR),
  quotaUpdatedAt: at(-10000), quota: [{ seconds: 18000, remaining: 72, resetAt: at(HOUR) }, { seconds: 604800, remaining: 46.04, resetAt: at(DAY) }] });
const pro = () => ({ id: 'b', email: 'b@example.test', status: 'assigned', planType: 'pro', endsAt: at(26 * DAY),
  quota: [{ seconds: 604800, remaining: 83, resetAt: at(DAY) }] });
const secrets = (_, p) => p?.field === 'code' ? { value: '761983', expiresInMs: 30000 } : p?.field === 'password' ? { value: 'pw-' + p.id } : {};

const settle = () => new Promise(r => setTimeout(r, 5));
let boxes = [];
/** A mounted card: `text` and `find` always read the latest render. */
function mount(view, o = {}) {
  const m = { view, busy: null, errors: [], ops: [], redraws: 0 };
  m.card = createExclusiveCard({ redraw: () => { m.redraws++; m.draw(); }, onError: e => m.errors.push(e), signin: () => o.signin, held: () => !!o.held, refresh: o.refresh,
    op: async (key, fn) => { m.ops.push(key); return await (o.op ? o.op(key, fn) : fn()) ?? true; } });
  m.draw = () => { m.rows = m.card.render(m.view, m.busy); return m; };
  m.nodes = () => m.rows.flatMap(r => r.all());
  m.text = () => m.rows.map(r => r.text).join(' ');
  m.find = key => m.nodes().find(n => n.dataset.fkey === key);
  m.click = async key => { await m.find(key).click({ stopPropagation() {} }); await settle(); };
  boxes.push(m);
  return m.draw();
}
beforeEach(() => { calls = []; clip = undefined; focused = true; reply = secrets; });
afterEach(() => { for (const m of boxes) m.card.reset(); boxes = []; });

test('the card shows the account, its quota, its term and one sign-in button', async () => {
  const m = mount({ exclusiveAccounts: [pro(), plus()] });
  await settle();
  const text = m.text();
  for (const v of ['a@example.test', 'Plus', '密码', '••••••••', '两步码', '761 983', '剩余额度', '更新于', '5 小时', '72%', '本周', '46%', '重置',
    '服务有效期', '剩 18 天', '一键上号']) assert.ok(text.includes(v), v + ' in ' + text);
  assert.ok(!text.includes('b@example.test'), 'one account at a time');
  assert.ok(!m.nodes().some(n => n.names.has('xc-status')) && !/xc-status/.test(m.nodes().map(n => n.className).join(' ')), 'nothing to say under the button');
  assert.deepEqual(m.nodes().filter(n => n.tag === 'progress').map(n => n.attrs.max ?? n.max), ['100', '100']);
});

test('the button says when it interrupts ChatGPT', () => {
  const warning = /会重启 ChatGPT，运行中的任务会中断/;
  assert.match(mount({ exclusiveAccounts: [plus()], restartsDesktop: true }).text(), warning);
  assert.doesNotMatch(mount({ exclusiveAccounts: [plus()] }).text(), warning);
  // Signing out and changing the account close it as well.
  for (const installedEmail of [plus().email, 'other@example.test']) {
    assert.match(mount({ exclusiveAccounts: [plus()], installedEmail, restoreRestartsDesktop: true }).text(), warning);
    assert.doesNotMatch(mount({ exclusiveAccounts: [plus()], installedEmail }).text(), warning);
  }
});

test('ChatGPT started since the card was drawn', async () => {
  const warning = /会重启 ChatGPT，运行中的任务会中断/;
  for (const [view, now, method] of [
    [{}, { restartsDesktop: true }, 'set_exclusive_current'],
    [{ installedEmail: 'other@example.test' }, { restoreRestartsDesktop: true }, 'set_exclusive_current'],
    [{ installedEmail: plus().email }, { restoreRestartsDesktop: true }, 'restore_personal'],
  ]) {
    let started = true;
    const m = mount({ exclusiveAccounts: [plus()], ...view }, { refresh: async () => { m.view = { ...m.view, ...(started ? now : {}) }; m.draw(); } });
    assert.doesNotMatch(m.text(), warning);
    await m.click('xc:login');
    assert.deepEqual(m.ops, [], 'not before it says so');
    assert.match(m.text(), warning);
    await m.click('xc:login');
    assert.equal(calls.filter(([name]) => name === method).length, 1);
    calls = [];
    // Nothing to say: one click is enough.
    started = false;
    const quiet = mount({ exclusiveAccounts: [plus()], ...view }, { refresh: async () => {} });
    await quiet.click('xc:login');
    assert.equal(calls.filter(([name]) => name === method).length, 1);
    calls = [];
  }
  // The account changed meanwhile, so the button means something else now.
  const m = mount({ exclusiveAccounts: [plus()] }, { refresh: async () => { m.view = { ...m.view, installedEmail: plus().email }; m.draw(); } });
  await m.click('xc:login');
  assert.deepEqual(m.ops, []);
});

test('nothing begins before a required update, but signing out stays possible', () => {
  const view = { exclusiveAccounts: [plus()] };
  assert.ok(!mount(view).find('xc:login').disabled);
  assert.equal(mount(view, { held: true }).find('xc:login').disabled, true);
  assert.ok(!mount({ ...view, installedEmail: 'a@example.test' }, { held: true }).find('xc:login').disabled);
});

test('untrusted text stays text and Pro has only the weekly window', () => {
  const m = mount({ exclusiveAccounts: [{ ...pro(), email: '<img src=x onerror=alert(1)>' }] });
  assert.ok(m.text().includes('<img src=x') && !m.nodes().some(n => n.tag === 'img'));
  assert.ok(!m.text().includes('5 小时'));
  assert.equal(m.find('xc:pick'), undefined, 'nothing to pick from');
});

test('no account yet', async () => {
  const m = mount({ exclusiveAccounts: [] });
  assert.match(m.text(), /等待管理员开通/);
  await m.click('xc:reload');
  assert.deepEqual(calls.map(c => c[0]), ['pull_now'], 'no secret is requested');
});

test('the password is read only on request and hides again', async () => {
  const m = mount({ exclusiveAccounts: [plus()] });
  await settle();
  assert.deepEqual(calls, [['exclusive_secret', { id: 'a', field: 'code' }]]);
  await m.click('xc:eye');
  assert.ok(m.text().includes('pw-a'));
  assert.equal(m.card.escape(), true);
  assert.ok(!m.text().includes('pw-a'));
  assert.equal(m.card.escape(), false, 'a second Escape closes the window');
  await m.click('xc:copy-password');
  assert.equal(clip, 'pw-a');
  assert.equal(ttl, 15000);
  assert.ok(!m.text().includes('pw-a'), 'copying does not reveal it');
  await m.click('xc:copy-code');
  assert.equal(clip, '761983');
  await m.click('xc:copy-email');
  assert.equal(clip, 'a@example.test');
});

test('losing focus drops the password and the code, also for a late reply', async () => {
  const m = mount({ exclusiveAccounts: [plus()] });
  await settle();
  await m.click('xc:eye');
  focused = false;
  listeners.blur();
  assert.ok(!m.text().includes('pw-a') && !m.text().includes('761 983'), m.text());
  let release;
  focused = true;
  reply = (_, p) => p.field === 'code' ? secrets(_, p) : new Promise(r => { release = () => r({ value: 'late' }); });
  const pending = m.find('xc:eye').click({});
  focused = false;
  listeners.blur();
  focused = true;
  release();
  await pending;
  assert.ok(!m.text().includes('late'));
});

test('a copied secret never outlives its code or its term', async () => {
  reply = (_, p) => p.field === 'code' ? { value: '761983', expiresInMs: 6000 } : secrets(_, p);
  const m = mount({ exclusiveAccounts: [{ ...plus(), endsAt: at(9000) }] });
  await settle();
  await m.click('xc:copy-code');
  assert.ok(ttl > 0 && ttl <= 6000, String(ttl));
  await m.click('xc:copy-password');
  assert.ok(ttl > 6000 && ttl <= 9000, String(ttl));
});

test('a code about to end is not copied', async () => {
  reply = () => ({ value: '761983', expiresInMs: 1500 });
  const m = mount({ exclusiveAccounts: [plus()] });
  await settle();
  assert.equal(m.find('xc:copy-code').disabled, true);
});

test('offline, expired and revoked accounts show no login details', async () => {
  reply = () => { throw new Error('网络连接失败，请稍后重试'); };
  const m = mount({ exclusiveAccounts: [plus()] });
  await settle();
  assert.match(m.text(), /网络已断开，暂时无法查看密码和动态码/);
  assert.equal(m.find('xc:eye'), undefined);
  calls = [];
  for (const [change, text] of [[{ endsAt: at(-1000) }, '已到期'], [{ status: 'needs_relogin' }, '重新授权'], [{ status: 'quota_pending' }, '正在核验']]) {
    const x = mount({ exclusiveAccounts: [{ ...plus(), ...change }] });
    await settle();
    assert.ok(x.text().includes(text), x.text());
    assert.equal(x.find('xc:eye'), undefined);
    assert.equal(x.find('xc:login').disabled, true);
    assert.ok(!x.nodes().some(n => n.attrs.role === 'switch'), 'no automatic switch without a usable card');
  }
  assert.deepEqual(calls, []);
});

test('offline, only actions that work without a network stay enabled', async () => {
  reply = () => { throw new Error('网络连接失败，请稍后重试'); };
  const view = { exclusiveAccounts: [plus()] };
  const m = mount(view);
  await settle();
  assert.match(m.text(), /离线 · 上次读数/);
  assert.equal(m.find('xc:refresh').disabled, true);
  assert.equal(m.find('xc:login').disabled, true);
  m.view = { ...view, installedEmail: 'a@example.test' };
  m.draw();
  assert.ok(m.text().includes('退出本机登录') && !m.find('xc:login').disabled, 'signing out is local');
  listeners.blur();
  reply = secrets;
  m.view = view;
  listeners.focus();
  await settle();
  assert.ok(m.text().includes('更新于') && !m.text().includes('离线'), m.text());
  assert.ok(!m.find('xc:refresh').disabled && !m.find('xc:login').disabled);
});

test('losing the network on a password read also drops the code', async () => {
  for (const key of ['xc:eye', 'xc:copy-password']) {
    reply = secrets;
    const m = mount({ exclusiveAccounts: [plus()] });
    await settle();
    assert.ok(m.text().includes('761 983'));
    reply = () => { throw new Error('网络连接失败，请稍后重试'); };
    await m.click(key);
    assert.ok(m.text().includes('网络已断开') && !m.text().includes('761 983'), m.text());
    assert.equal(m.find('xc:copy-code'), undefined);
    assert.deepEqual(m.errors, []);
    m.card.reset();
  }
  reply = (_, p) => { if (p.field === 'password') throw new Error('读取失败'); return secrets(_, p); };
  const m = mount({ exclusiveAccounts: [plus()] });
  await settle();
  await m.click('xc:eye');
  assert.deepEqual(m.errors, ['读取失败']);
  assert.ok(m.text().includes('761 983'), 'another failure keeps the code');
});

test('the code returns after the network does, also when the window lost focus', async () => {
  reply = () => { throw new Error('网络连接失败，请稍后重试'); };
  const m = mount({ exclusiveAccounts: [plus()] });
  await settle();
  assert.match(m.text(), /网络已断开/);
  listeners.blur();
  reply = secrets;
  listeners.focus();
  await settle();
  assert.ok(m.text().includes('761 983') && !m.text().includes('网络已断开'), m.text());
});

test('masking a password in place also resets its button', async () => {
  const m = mount({ exclusiveAccounts: [plus()] });
  await settle();
  await m.click('xc:eye');
  const eye = m.find('xc:eye');
  assert.equal(eye.attrs['aria-label'] ?? eye.ariaLabel, '隐藏密码');
  m.card.hide();
  assert.equal(eye.attrs['aria-label'], '显示密码');
  assert.equal(eye.attrs.title, '显示密码');
});

test('a hidden card keeps no login details and asks for none', async () => {
  const m = mount({ exclusiveAccounts: [plus()] });
  await settle();
  await m.click('xc:eye');
  assert.ok(m.text().includes('pw-a') && m.text().includes('761 983'));
  m.card.hide();
  // The page stays in the document, so its old nodes must be wiped too.
  assert.ok(!m.text().includes('pw-a') && !m.text().includes('761 983'), m.text());
  calls = [];
  listeners.blur();
  listeners.focus();
  await settle();
  assert.deepEqual(calls, []);
  m.draw();
  await settle();
  assert.ok(m.text().includes('761 983') && !m.text().includes('pw-a'), 'the card resumes when shown again');
});

test('sign in, switch and sign out act on this computer', async () => {
  const m = mount({ exclusiveAccounts: [plus(), pro()] });
  await m.click('xc:login');
  m.view = { ...m.view, installedEmail: 'b@example.test' };
  m.card.reset();
  m.draw();
  assert.ok(m.text().includes('b@example.test') && m.text().includes('退出本机登录'), 'opens on the installed account');
  await m.click('xc:login');
  m.view = { ...m.view, installedEmail: 'other@example.test' };
  m.draw();
  assert.ok(m.text().includes('切换到此账号') && m.text().includes('本机当前使用 other@example.test'));
  assert.deepEqual(calls.filter(c => c[0] !== 'exclusive_secret'), [['set_exclusive_current', { id: 'a' }], ['restore_personal', {}]]);
  assert.deepEqual(m.ops, ['exclusive-login', 'exclusive-logout']);
  m.busy = 'exclusive-login';
  m.draw();
  assert.ok(m.text().includes('切换期间已收起登录资料') && m.find('xc:login').disabled && m.text().includes('切换中…'));
});

test('a sign-in that has not finished can be cancelled', async () => {
  const m = mount({ exclusiveAccounts: [plus()], exclusiveSwitching: true });
  assert.ok(m.text().includes('取消上号'));
  await m.click('xc:login');
  assert.deepEqual(calls.at(-1), ['stop_hosting', { cancel: 'a' }], 'and that card shall not come by itself');
});

test('an exhausted account is not offered, and one past its reset is', () => {
  const empty = { ...plus(), quota: [{ seconds: 18000, remaining: 0, resetAt: at(HOUR) }, { seconds: 604800, remaining: 40 }] };
  let m = mount({ exclusiveAccounts: [empty], exclusiveAllExhausted: true });
  assert.ok(m.find('xc:login').disabled && m.text().includes('已用完') && m.text().includes('所有账号的额度都已用完'));
  empty.quota[0].resetAt = at(-HOUR);
  m = mount({ exclusiveAccounts: [empty] });
  assert.ok(!m.find('xc:login').disabled && m.text().includes('待更新'));
  assert.equal(exclusiveExhausted(empty, Date.now()), false);
});

test('a quota error keeps the windows that are still valid', () => {
  const card = { ...plus(), quotaError: '额度读取失败', quota: [{ seconds: 604800, remaining: 80.46, resetAt: at(DAY) }] };
  const text = mount({ exclusiveAccounts: [card] }).text();
  for (const v of ['5 小时', '待更新', '80.5%', '额度读取失败', '上次读数']) assert.ok(text.includes(v), v);
});

test('refreshing sends only an ID, and the card has no switch however many accounts there are', async () => {
  const m = mount({ exclusiveAccounts: [plus()] });
  await settle();
  calls = [];
  await m.click('xc:refresh');
  assert.deepEqual(calls, [['refresh_exclusive', { id: 'a' }]]);
  for (const exclusiveAccounts of [[plus()], [plus(), pro()]]) {
    const card = mount({ exclusiveAccounts, exclusiveAutoSwitch: true, installedEmail: 'x@example.test' });
    assert.ok(!card.find('exclusive-auto') && !card.text().includes('自动切换'));
    assert.ok(card.text().includes('切换到此账号'), 'switching by hand stays');
  }
});

/** The switch of the settings window. */
function autoSwitch(view, o = {}) {
  const m = { view: { userKind: 'exclusive', ...view }, busy: null, online: true, user: 'u', ops: [], signin: null, refreshed: 0 };
  m.auto = createAutoSwitch({ labelledby: 'x', redraw: () => m.draw(), refresh: () => { m.refreshed++; }, identity: () => m.user, signin: () => m.signin,
    op: async (key, fn) => { m.ops.push(key); return o.op ? o.op(key, fn, m) : await fn() ?? true; } });
  m.draw = () => { m.shown = m.auto.render(m.view, m.busy, m.online); return m; };
  m.click = async () => { m.auto.control.click({ stopPropagation() {} }); await settle(); return m; };
  m.on = () => m.auto.control.getAttribute('aria-checked') === 'true';
  return m.draw();
}

test('only somebody with two accounts in service has automatic switching to set', () => {
  const ended = { ...pro(), endsAt: at(-1000) }, stopped = { ...pro(), endsAt: '', status: 'fault' }, relogin = { ...pro(), status: 'needs_relogin' };
  for (const [cards, n] of [[undefined, 0], [[], 0], [[plus()], 1], [[plus(), ended], 1], [[plus(), { ...pro(), status: 'expired' }], 1],
    [[plus(), pro()], 2], [[plus(), stopped], 2], [[plus(), relogin], 2]]) {
    assert.equal(cardsInService(cards, Date.now()), n);
    for (const exclusiveAutoSwitch of [false, true]) assert.equal(autoSwitch({ exclusiveAccounts: cards, exclusiveAutoSwitch }).shown, n > 1);
  }
  assert.equal(autoSwitch({ userKind: 'pool', exclusiveAccounts: [plus(), pro()] }).shown, false);
  const m = autoSwitch({ exclusiveAccounts: [plus()], exclusiveAutoSwitch: true });
  m.view.exclusiveAccounts.push(pro());
  assert.ok(m.draw().shown && m.on(), 'the saved value comes back with the second account');
});

test('automatic switching saves a boolean, reverts a failure and checks what was saved', async () => {
  const exclusiveAccounts = [plus(), pro()];
  const m = await autoSwitch({ exclusiveAccounts }).click();
  assert.deepEqual(calls, [['set_exclusive_auto_switch', { enabled: true }]]);
  assert.match(m.auto.desc.text, /待核实/);
  assert.equal(m.refreshed, 1);
  m.view.exclusiveAutoSwitch = true;
  m.draw();
  assert.ok(m.on() && !/待核实/.test(m.auto.desc.text));

  const failed = await autoSwitch({ exclusiveAccounts }, { op: async () => false }).click();
  assert.ok(!failed.on() && /保存失败/.test(failed.auto.desc.text));
  failed.user = 'somebody else';
  assert.doesNotMatch(failed.draw().auto.desc.text, /保存失败/);

  const slow = Promise.withResolvers();
  const waiting = autoSwitch({ exclusiveAccounts }, { op: () => slow.promise });
  await waiting.click();
  waiting.busy = 'exclusive-auto';
  waiting.draw();
  assert.ok(waiting.on() && !waiting.auto.control.disabled && /保存中/.test(waiting.auto.desc.text), 'keeps focus and value during its own write');
  waiting.user = 'somebody else';
  slow.resolve(true);
  await settle();
  assert.equal(waiting.refreshed, 0, 'an answer for the previous user is dropped');
});

test('automatic switching waits for the network, a sign-in and other operations', () => {
  const m = autoSwitch({ exclusiveAccounts: [plus(), pro()] });
  assert.equal(m.auto.control.disabled, false);
  for (const [on, off] of [[() => { m.online = false; }, () => { m.online = true; }], [() => { m.signin = { phase: 'window' }; }, () => { m.signin = null; }],
    [() => { m.view.exclusiveSwitching = true; }, () => { m.view.exclusiveSwitching = false; }], [() => { m.busy = 'exclusive-login'; }, () => { m.busy = null; }]]) {
    on();
    assert.ok(m.draw().auto.control.disabled && m.shown);
    off();
    assert.equal(m.draw().auto.control.disabled, false);
  }
});

test('the term follows the server clock', () => {
  const snap = stampSnapshot({ view: { serverTime: at(18 * DAY - HOUR - 30000), exclusiveAccounts: [plus()] } });
  assert.match(mount(snap.view).text(), /剩 (30|29) 秒/);
  const now = Date.now();
  for (const [ms, text] of [[-1, '已到期'], [90000, '剩 1 分钟'], [5 * HOUR, '剩 5 小时'], [DAY + HOUR, '剩 2 天']]) {
    assert.equal(termLeft(new Date(now + ms).toISOString(), now), text);
  }
});

test('an expired card waits for a snapshot instead of redrawing every second', () => {
  const delays = [], real = globalThis.setTimeout;
  globalThis.setTimeout = (_, ms) => { delays.push(ms); return 0; };
  try {
    mount({ exclusiveAccounts: [{ ...plus(), quota: [], endsAt: at(-60000) }] });
    mount({ exclusiveAccounts: [{ ...plus(), quota: [], endsAt: at(30000) }] });
  } finally { globalThis.setTimeout = real; }
  assert.deepEqual(delays, [60000, 1000]);
});

test('a late clipboard acknowledgement cannot follow A to B or back to A', async t => {
  let finish;
  t.mock.method(window.Clipboard, 'SetText', () => new Promise(resolve => { finish = resolve; }));
  const m = mount({ exclusiveAccounts: [plus(), pro()] });
  await settle();
  const pending = m.click('xc:copy-email');
  m.view = { exclusiveAccounts: [pro()] };
  m.draw();
  m.view = { exclusiveAccounts: [plus()] };
  m.draw();
  finish();
  await pending;
  assert.equal(m.find('xc:copy-email').attrs['aria-label'], '复制邮箱');
});

test('read-only, switching and native hide stop reads even during redraws', async () => {
  const m = mount({ exclusiveAccounts: [plus()] });
  await m.click('xc:eye');
  m.view.lifecycle = { readOnly: true };
  calls = [];
  m.draw();
  assert.ok(!m.text().includes('pw-a') && !m.text().includes('761 983'));
  assert.ok(m.find('xc:refresh').disabled);
  m.view.lifecycle = {};
  m.view.exclusiveSwitching = true;
  m.draw();
  await settle();
  m.card.reset();
  m.view.exclusiveSwitching = false;
  m.draw();
  await settle();
  assert.deepEqual(calls, []);
  m.card.show();
  await settle();
  assert.equal(calls.length, 1);
});

test('unverified zero is distinct from confirmed exhaustion', () => {
  const old = { ...plus(), quotaError: '上次查询失败', quota: [{ seconds: 18000, remaining: 0 }] };
  const m = mount({ exclusiveAccounts: [old, pro()], exclusiveAllExhausted: true });
  assert.equal(exclusiveExhausted(old, Date.now()), false);
  assert.match(m.text(), /待核验/);
  assert.doesNotMatch(m.text(), /所有账号的额度都已用完/);
});

test('a stale zero and a partial Plus sample are marked for verification', () => {
  const now = Date.now();
  const quota = [{ seconds: 18000, remaining: 0 }, { seconds: 604800, remaining: 40 }];
  assert.equal(exclusiveExhausted({ ...plus(), quota, quotaUpdatedAt: at(-46 * 60000) }, now), false);
  assert.equal(exclusiveExhausted({ ...plus(), quota: quota.slice(0, 1) }, now), false);
  assert.equal(exclusiveExhausted({ ...plus(), quota }, now), true);
});

test('a used-up card that needs a sign-in can be signed in to', () => {
  const quota = [{ seconds: 18000, remaining: 0 }, { seconds: 604800, remaining: 40 }];
  for (const [login, disabled] of [['broken', false], ['required', false], ['server', false], ['device', true]]) {
    const m = mount({ exclusiveClientLogin: true, exclusiveAccounts: [{ ...plus(), login, quota }] });
    assert.equal(!!m.find('xc:login').disabled, disabled, login);
  }
});

test('opening the picker invalidates a password even if the menu has already closed', async t => {
  const task = Promise.withResolvers();
  reply = (method, p) => p.field === 'password' ? task.promise : secrets(method, p);
  const m = mount({ exclusiveAccounts: [plus(), pro()] });
  await settle();
  const pending = m.click('xc:eye');
  const noop = () => {};
  Object.assign(Element.prototype, { focus: noop, getBoundingClientRect: () => ({ top: 12, bottom: 36, width: 220 }) });
  Object.assign(document, { body: new Element('body'), removeEventListener: noop });
  window.removeEventListener = noop;
  t.after(() => {
    delete Element.prototype.focus;
    delete Element.prototype.getBoundingClientRect;
    delete document.body;
    delete document.removeEventListener;
    delete window.removeEventListener;
  });
  await m.click('xc:pick');
  assert.doesNotMatch(m.text(), /761 983/);
  listeners.keydown({ key: 'Escape', preventDefault: noop, stopPropagation: noop });
  task.resolve({ value: 'never-shown' });
  await pending;
  assert.doesNotMatch(m.text(), /never-shown/);
});

test('a slow password read visibly disables the guarded code action', async () => {
  const task = Promise.withResolvers();
  reply = (method, p) => p.field === 'password' ? task.promise : secrets(method, p);
  const m = mount({ exclusiveAccounts: [plus()] });
  await new Promise(resolve => setImmediate(resolve));
  assert.equal(m.find('xc:copy-code').disabled, false);
  const pending = m.find('xc:eye').click({ stopPropagation() {} });
  assert.equal(m.find('xc:copy-code').disabled, true);
  assert.match(m.text(), /暂不能复制两步码/);
  task.resolve({ value: 'fixture' });
  await pending;
  await new Promise(resolve => setImmediate(resolve));
  assert.equal(m.find('xc:copy-code').disabled, false);
});

const unseen = () => ({ id: 'a', email: 'a@example.test', status: 'assigned', planType: 'plus', login: 'required', endsAt: at(20 * DAY) });

test('a card without a login on this computer starts the sign-in', async () => {
  const m = mount({ exclusiveAccounts: [unseen()], exclusiveClientLogin: true });
  await settle();
  assert.ok(m.text().includes('第一次上号会打开登录窗口') && m.text().includes('上号后显示') && !m.text().includes('待核验') && !m.text().includes('5 小时'), m.text());
  assert.ok(m.find('xc:refresh').disabled && !m.find('xc:login').disabled);
  assert.ok(m.text().includes('761 983'), 'the login details stay at hand');
  await m.click('xc:login');
  assert.deepEqual(calls.filter(c => c[0] !== 'exclusive_secret'), [['start_card_signin', { id: 'a' }]]);
  // One that the server can deliver as well moves over to its own login.
  calls = [];
  const old = mount({ exclusiveAccounts: [{ ...plus(), login: 'server' }], exclusiveClientLogin: true });
  await old.click('xc:login');
  assert.ok(calls.some(c => c[0] === 'start_card_signin'));
  calls = [];
  for (const view of [{ exclusiveAccounts: [{ ...plus(), login: 'server' }] }, { exclusiveAccounts: [{ ...plus(), login: 'device' }], exclusiveClientLogin: true }]) {
    await mount(view).click('xc:login');
  }
  assert.deepEqual(calls.filter(c => c[0] !== 'exclusive_secret').map(c => c[0]), ['set_exclusive_current', 'set_exclusive_current']);
  assert.ok(mount({ exclusiveAccounts: [{ ...unseen(), login: 'broken' }] }).text().includes('需要重新登录一次'));
});

test('the card follows the sign-in in its window', async () => {
  const signin = { id: 'a', phase: 'window', step: '填写邮箱' };
  const m = mount({ exclusiveAccounts: [unseen(), pro()], exclusiveClientLogin: true }, { signin });
  await settle();
  assert.ok(m.text().includes('正在登录') && !m.text().includes('填写邮箱') && m.text().includes('取消登录') && !m.text().includes('一键上号'), m.text());
  Object.assign(signin, { step: '正在等邮箱验证码', until: Date.now() + 60000 });
  m.draw();
  assert.ok(m.text().includes('正在等邮箱验证码'));
  assert.ok(m.text().includes('761 983'), 'for a step that has to be done by hand');
  await m.click('xc:signin-show');
  await m.click('xc:login');
  assert.deepEqual(calls.filter(c => c[0] !== 'exclusive_secret').map(c => c[0]), ['show_card_signin', 'cancel_card_signin']);
  Object.assign(signin, { phase: 'browser', step: '请在浏览器里登录', note: '用下面的按钮复制', ask: true });
  m.draw();
  assert.ok(m.text().includes('用下面的按钮复制') && !m.find('xc:signin-show'));
  Object.assign(signin, { phase: 'installing', step: '登录成功，正在上号', note: '', ask: false });
  m.draw();
  assert.ok(m.find('xc:login').disabled && !m.text().includes('761 983'));
  Object.assign(signin, { step: '等待换 IP', note: '当前 IP 在中国大陆，换到支持的地区后自动上号', ask: true });
  m.draw();
  assert.ok(/等待换 IP.*后自动上号/.test(m.text()) && !m.text().includes('正在上号') && !m.nodes().some(n => /spinner/.test(n.className)));
  calls = [];
  await m.click('xc:login');
  assert.deepEqual(calls.map(c => c[0]), ['cancel_card_signin'], 'nobody has to wait for that');
  Object.assign(signin, { note: '', ask: false });
  Object.assign(signin, { phase: 'done', step: '' });
  m.draw();
  assert.ok(m.text().includes('一键上号') && !m.text().includes('正在登录'));
});

test('a sign-in under way can always be cancelled', async () => {
  const pause = { rule: 'score', text: '停用时 IP 评分 41，低于 60', canContinue: true, cardId: 'a', heldAt: 5, title: 't', notice: 'n' };
  const signin = { id: 'a', phase: 'window', step: '填写邮箱' };
  for (const view of [{ exclusiveAccounts: [unseen()], pause, secretsPaused: true }, { exclusiveAccounts: [unseen()], pauseOver: true }, { exclusiveAccounts: [], shop: true }]) {
    calls = [];
    const m = mount(view, { signin });
    assert.ok(m.text().includes('取消登录') && !m.text().includes('一键上号') && !m.find('xc:go-on'), m.text());
    await m.click('xc:login');
    assert.ok(calls.some(c => c[0] === 'cancel_card_signin'));
  }
  // The window says why it has stopped. Here the notice above does.
  const stopped = { id: 'a', phase: 'window', step: '已暂停', note: '停用时 IP 评分 41，低于 60。', ask: true, show: 'paused' };
  assert.ok(!mount({ exclusiveAccounts: [unseen()], pause }, { signin: stopped }).text().includes('评分 41'));
  assert.ok(mount({ exclusiveAccounts: [unseen()] }, { signin: stopped }).text().includes('评分 41'), 'without a notice above');
  // The server would refuse the details for the same reason.
  calls = [];
  const waits = { id: 'a', phase: 'window', step: '填写密码' }, m = mount({ exclusiveAccounts: [unseen()] }, { signin: waits });
  await settle();
  assert.ok(m.text().includes('761 983'));
  Object.assign(waits, { step: '等待换 IP', note: '当前 IP 在中国大陆，换到支持的地区后自动继续登录', ask: true, show: 'paused' });
  m.draw();
  calls = [];
  await settle();
  assert.ok(/等待换 IP.*自动继续登录/.test(m.text()) && !/761 983|密码|两步码/.test(m.text()), m.text());
  assert.ok(!calls.some(([name]) => name === 'exclusive_secret'));
  Object.assign(waits, { step: '填写密码', note: '', ask: false, show: '' });
  m.draw();
  await settle();
  assert.ok(m.text().includes('761 983'), 'and comes back');
});

test('switching by itself signs in to the other cards as well', async () => {
  const other = { ...unseen(), id: 'c', email: 'c@example.test' };
  await autoSwitch({ exclusiveAccounts: [{ ...plus(), login: 'device' }, other], installedEmail: 'a@example.test' }).click();
  assert.deepEqual(calls, [['set_exclusive_auto_switch', { enabled: true }], ['start_card_signin', {}]]);
  calls = [];
  await autoSwitch({ exclusiveAccounts: [{ ...plus(), login: 'device' }, { ...pro(), login: 'device' }], installedEmail: 'a@example.test' }).click();
  await autoSwitch({ exclusiveAccounts: [{ ...plus(), login: 'device' }, other] }).click();
  assert.ok(!calls.some(c => c[0] === 'start_card_signin'), 'nothing to sign in to, or no card in use yet');
});

test('a login that waited for the server stops being an error once that is settled', () => {
  const signin = { id: 'a', phase: 'failed', error: '登录成功了，但暂时连不上服务器。', kept: true };
  assert.ok(mount({ exclusiveAccounts: [unseen()], signinWaits: ['a'] }, { signin }).text().includes('暂时连不上服务器'));
  const gone = mount({ exclusiveAccounts: [unseen()] }, { signin }); // the administrator has changed the account since
  assert.ok(!gone.text().includes('暂时连不上服务器') && gone.text().includes('一键上号'));
  const there = { ...unseen(), login: 'device' };
  const m = mount({ exclusiveAccounts: [there] }, { signin });
  assert.ok(!m.text().includes('暂时连不上服务器') && m.text().includes('一键上号'));
  assert.ok(mount({ exclusiveAccounts: [there] }, { signin: { ...signin, kept: false, error: '账号已登录好，还没有上号。' } }).text().includes('还没有上号'));
});

test('a failed sign-in says what happens next', async () => {
  const signin = { id: 'gone', newId: 'a', phase: 'failed', error: 'OpenAI 没有接受密码。已经自动换了一个新账号' };
  const m = mount({ exclusiveAccounts: [unseen()] }, { signin });
  assert.ok(m.text().includes('已经自动换了一个新账号') && m.text().includes('一键上号') && !m.find('xc:signin-old'));
  await m.click('xc:signin-ok');
  assert.ok(calls.some(c => c[0] === 'stop_card_signin') && !calls.some(c => c[0] === 'cancel_card_signin'), 'nobody has cancelled anything');
  // While the server can still deliver the card, that way stays open.
  const old = mount({ exclusiveAccounts: [{ ...plus(), login: 'server' }], exclusiveClientLogin: true }, { signin: { id: 'a', phase: 'failed', error: '没有登录成功' } });
  await old.click('xc:signin-old');
  assert.ok(calls.some(c => c[0] === 'set_exclusive_current' && c[1].id === 'a'));
  // Nothing left to use while a new account is on its way.
  assert.match(mount({ exclusiveAccounts: [] }, { signin: { id: 'gone', phase: 'failed', error: '正在为你准备新账号' } }).text(), /正在为你准备新账号.*等待管理员开通/);
});

test('cards that wait for something say so', async () => {
  for (const [change, text] of [[{ status: 'update_required' }, '更新到最新版本'], [{ status: 'fault' }, '请联系管理员处理']]) {
    const m = mount({ exclusiveAccounts: [{ ...unseen(), login: '', ...change }] });
    await settle();
    assert.ok(m.text().includes(text) && m.find('xc:login').disabled, m.text());
  }
  const paused = mount({ exclusiveAccounts: [{ ...unseen(), endsAt: '' }] });
  await settle();
  assert.ok(paused.text().includes('已暂停计时') && !paused.find('xc:login').disabled && !paused.text().includes('NaN'), paused.text());
  await paused.click('xc:copy-password');
  assert.equal(ttl, 15000);
});

test('a click counts although the window loses the focus right after it', async () => {
  const m = mount({ exclusiveAccounts: [plus()] }, { refresh: async () => { listeners.blur(); } });
  await m.click('xc:login');
  assert.deepEqual(m.ops, ['exclusive-login']);
  listeners.focus();
});

test('a refresh can block the click or change which restart warning applies', async () => {
  for (const [before, after] of [
    [{}, { isReturnInFlight: true }],
    [{}, { exclusiveSwitching: true }],
    [{ installedEmail: plus().email, restartsDesktop: true }, { restoreRestartsDesktop: true }],
    [{ restoreRestartsDesktop: true }, { restartsDesktop: true }],
  ]) {
    const m = mount({ exclusiveAccounts: [plus()], ...before }, { refresh: async () => {
      m.view = { ...m.view, ...after };
      m.draw();
    } });
    await m.click('xc:login');
    assert.deepEqual(m.ops, []);
  }
});

test('Escape masks the existing password even while a button holds the next redraw', async () => {
  const m = mount({ exclusiveAccounts: [plus()] });
  await m.click('xc:eye');
  const visible = m.rows;
  assert.match(visible.map(row => row.text).join(''), /pw-a/);
  m.draw = () => {};
  assert.equal(m.card.escape(), true);
  assert.doesNotMatch(visible.map(row => row.text).join(''), /pw-a/);
});

test('a push revoking a card masks both fields before releasing a pressed button', async () => {
  const m = mount({ exclusiveAccounts: [plus()] });
  await m.click('xc:eye');
  assert.match(m.text(), /pw-a/);
  m.card.checkAccess({ exclusiveAccounts: [] });
  assert.doesNotMatch(m.text(), /pw-a|761 983/);
});

test('the address of the computer is under the account, as far as it is known', () => {
  const text = address => mount({ exclusiveAccounts: [plus()], address }).text();
  assert.match(text({ place: '日本 东京', type: '住宅', score: 83, grade: 'A' }), /服务有效期.*IP 纯净度日本 东京 · 住宅83A/);
  assert.match(text({ place: '日本 东京' }), /IP 纯净度日本 东京/);
  assert.match(text({ score: 0, low: true }), /IP 纯净度0/);
  assert.doesNotMatch(text(undefined), /IP 纯净度/);
  // One that is still to come is not one that is missing.
  const waits = address => mount({ exclusiveAccounts: [plus()], address }).nodes().some(n => /xc-ip__waits/.test(n.className));
  assert.deepEqual([{ asking: true }, { place: '日本 东京', asking: true }, { place: '日本 东京' }, { score: 83 }].map(waits), [true, true, false, false]);
  const classes = low => mount({ exclusiveAccounts: [plus()], address: { score: 41, low } }).nodes().map(n => n.className).join(' ');
  assert.match(classes(true), /xc-ip is-low/);
  assert.doesNotMatch(classes(false), /is-low/);
});

test('a paused card shows no secrets, and only a low score has a way on', async () => {
  const pause = { rule: 'score', text: '停用时 IP 评分 41，低于 60。换 IP 后自动恢复', canContinue: true, title: 'IP 评分 41，低于 60', notice: '继续使用后，如果账号被封，不补发、不退款。', cardId: 'a', heldAt: 7 };
  const body = document.body = new Element('body');
  Element.prototype.focus = () => {};
  const m = mount({ exclusiveAccounts: [plus(), pro()], pause });
  await settle();
  for (const gone of ['密码', '两步码', '剩余额度', '一键上号']) assert.ok(!m.text().includes(gone), gone);
  assert.match(m.text(), /服务有效期.*继续使用/);
  assert.ok(!calls.some(([name]) => name === 'exclusive_secret'), 'no code is fetched');
  const dialog = () => body.children.at(-1).children[0];
  const press = label => dialog().all().find(n => n.tag === 'button' && n.text === label).click({ stopPropagation() {} });

  await m.click('xc:go-on');
  assert.match(dialog().text, /IP 评分 41，低于 60继续使用后，如果账号被封，不补发、不退款。仍要继续换 IP/);
  press('换 IP');
  assert.ok(!calls.some(([name]) => name === 'ip_continue'));

  // Another pause since then: the question on the screen is not about it.
  await m.click('xc:go-on');
  const shown = body.children.length;
  m.view = { ...m.view, pause: { ...pause, heldAt: 8 } };
  m.draw();
  assert.ok(!body.children.at(-1).names.has('is-open'), 'the old question is gone');
  await m.click('xc:go-on');
  assert.equal(body.children.length, shown + 1);
  press('仍要继续');
  await settle();
  assert.deepEqual(calls.filter(([name]) => name === 'ip_continue'), [['ip_continue', { cardId: 'a', heldAt: 8 }]]);

  const back = mount({ exclusiveAccounts: [plus()], pauseOver: true, exclusiveSwitching: true, lifecycle: { desktopPhase: 'waiting_install' } }).text();
  assert.match(back, /a@example\.test.*服务有效期/);
  assert.doesNotMatch(back, /操作受限|正在将此账号|取消上号|剩余额度|密码/);
  assert.ok(!mount({ exclusiveAccounts: [plus()], pause: { rule: 'region', text: 'x' } }).text().includes('继续使用'));
  assert.ok(!mount({ exclusiveAccounts: [plus()], pause: { ...pause, cardId: 'b' } }).text().includes('继续使用'), 'the question is about another account');
});

test('a pause question belongs to one visible card and one press', async () => {
  const body = document.body = new Element('body');
  Element.prototype.focus = () => {};
  const pause = { rule: 'score', canContinue: true, title: 'title', notice: 'notice', cardId: 'a', heldAt: 7 };
  const m = mount({ exclusiveAccounts: [plus(), pro()], pause });
  const ask = async () => {
    await m.click('xc:go-on');
    const scrim = body.children.at(-1);
    assert.ok(scrim.names.has('is-open'));
    const button = scrim.all().find(n => n.tag === 'button' && n.text === '仍要继续');
    return { scrim, confirm: () => button.click({ stopPropagation() {} }) };
  };
  const old = await ask();
  m.card.checkAccess({ ...m.view, pause: { ...pause, heldAt: 8 } });
  assert.ok(old.scrim.inert, 'the change cannot wait for pointerup');
  m.draw();
  const next = await ask();
  old.confirm();
  assert.ok(!next.scrim.inert);
  m.card.reset();
  m.card.show();
  next.confirm();
  assert.deepEqual(m.ops, []);
  const last = await ask();
  last.confirm();
  last.confirm();
  assert.deepEqual(m.ops, ['ip-continue']);
});

test('a sign-in refused for a low score can go on right here', async () => {
  const body = document.body = new Element('body');
  Element.prototype.focus = () => {};
  const signinPause = { rule: 'score', text: '当前 IP 评分 41，低于 60。换 IP 后再上号', canContinue: true, title: 'IP 评分 41，低于 60', notice: '继续使用后，如果账号被封，不补发、不退款。', cardId: 'a', heldAt: 7, line: 60 };
  const signin = { id: 'a', phase: 'failed', error: '当前 IP 评分 41，低于 60。换 IP 后再上号。' };
  const m = mount({ exclusiveAccounts: [unseen(), pro()], signinPause }, { signin });
  assert.match(m.text(), /换 IP 后再上号。继续使用知道了/);
  const answer = label => body.children.at(-1).all().find(n => n.tag === 'button' && n.text === label).click({ stopPropagation() {} });
  await m.click('xc:signin-go-on');
  assert.match(body.children.at(-1).text, /IP 评分 41，低于 60继续使用后，如果账号被封，不补发、不退款。仍要继续换 IP/);
  answer('换 IP');
  // The line has changed while the question was open: it asks anew.
  await m.click('xc:signin-go-on');
  const old = body.children.at(-1);
  m.view = { ...m.view, signinPause: { ...signinPause, line: 50, title: 'IP 评分 41，低于 50' } };
  m.card.checkAccess(m.view);
  assert.ok(old.inert);
  m.draw();
  assert.ok(!calls.some(([name]) => /ip_continue|start_card/.test(name)));
  await m.click('xc:signin-go-on');
  answer('仍要继续');
  await settle();
  assert.deepEqual(calls.filter(([name]) => /ip_continue|start_card/.test(name)), [['ip_continue', { cardId: 'a', heldAt: 7, line: 50, signin: true }], ['start_card_signin', { id: 'a' }]]);

  // An account that shall only be able to take over does not replace the one in use.
  calls = [];
  const spare = mount({ exclusiveAccounts: [unseen(), pro()], signinPause, exclusiveAutoSwitch: true }, { signin: { ...signin, spare: true } });
  await spare.click('xc:signin-go-on');
  answer('仍要继续');
  await settle();
  assert.deepEqual(calls.filter(([name]) => /ip_continue|start_card/.test(name)).map(([name, p]) => [name, p?.id]), [['ip_continue', undefined], ['start_card_signin', undefined]]);
  // Switching by itself is turned off elsewhere while the question is open.
  calls = [];
  await spare.click('xc:signin-go-on');
  const open = body.children.at(-1);
  spare.view = { ...spare.view, exclusiveAutoSwitch: false };
  spare.draw();
  assert.ok(open.inert && !spare.find('xc:signin-go-on'));
  open.all().find(n => n.tag === 'button' && n.text === '仍要继续').click({ stopPropagation() {} });
  await settle();
  assert.ok(!calls.some(([name]) => /ip_continue|start_card/.test(name)));
  for (const view of [{ exclusiveAutoSwitch: false }, { exclusiveAutoSwitch: true, pause: { ...signinPause, cardId: 'b' }, installedEmail: pro().email }]) {
    const m = mount({ exclusiveAccounts: [unseen(), pro()], signinPause, ...view }, { signin: { ...signin, spare: true } });
    assert.ok(!m.find('xc:signin-go-on'), JSON.stringify(view));
  }

  // Only for that account, only after that refusal, and never for a region.
  for (const [view, state] of [[{ signinPause: { ...signinPause, cardId: 'b' } }, signin], [{ signinPause: { rule: 'region', text: 'x' } }, signin], [{}, signin],
    [{ signinPause }, undefined], [{ signinPause }, { id: 'b', phase: 'failed', error: 'x' }]]) {
    assert.ok(!mount({ exclusiveAccounts: [unseen(), pro()], ...view }, { signin: state }).text().includes('继续使用'), JSON.stringify([view, state]));
  }
});

test('an account change or an empty list cancels the pause question', async () => {
  const body = document.body = new Element('body');
  Element.prototype.focus = () => {};
  const pause = { rule: 'score', canContinue: true, title: 'title', notice: 'notice', cardId: 'a', heldAt: 7 };
  for (const change of [{ exclusiveAccounts: [] }, { installedEmail: pro().email }, { lifecycle: { readOnly: true } }]) {
    const m = mount({ exclusiveAccounts: [plus(), pro()], pause });
    await m.click('xc:go-on');
    const scrim = body.children.at(-1);
    m.view = { ...m.view, ...change };
    m.draw();
    assert.ok(scrim.inert);
    assert.deepEqual(m.ops, []);
  }
});

test('an undisplayed pause still masks secrets and stops requests', async () => {
  const m = mount({ exclusiveAccounts: [plus()] });
  await m.click('xc:eye');
  assert.match(m.text(), /pw-a/);
  const hidden = { ...m.view, secretsPaused: true };
  m.card.checkAccess(hidden);
  assert.doesNotMatch(m.text(), /pw-a|761 983/);
  calls = [];
  m.view = hidden;
  m.draw();
  await settle();
  assert.doesNotMatch(m.text(), /密码|两步码|继续使用/);
  assert.deepEqual(calls, []);
});

test('pausing wipes the previously rendered password and code', async () => {
  const options = {};
  const m = mount({ exclusiveAccounts: [{ ...plus(), login: 'server' }] }, options);
  await m.click('xc:eye');
  const old = m.rows;
  assert.match(m.text(), /pw-a/);
  options.signin = { phase: 'failed', id: 'a' };
  m.view = { ...m.view, pause: { rule: 'region' }, exclusiveAllExhausted: true };
  m.draw();
  assert.doesNotMatch(old.map(n => n.text).join(' '), /pw-a|761 983/);
  assert.doesNotMatch(m.text(), /密码|两步码/);
});

test('a pause during the pre-click refresh cancels the pending action', async () => {
  const m = mount({ exclusiveAccounts: [plus()] }, { refresh: async () => {
    m.view = { ...m.view, pause: { rule: 'region' } };
    m.draw();
  } });
  await m.click('xc:login');
  assert.deepEqual(m.ops, []);
});

test('a paused card suppresses quota alerts and fallback sign-in', () => {
  const m = mount({ exclusiveAccounts: [{ ...plus(), login: 'server' }], pause: { rule: 'region' },
    exclusiveAllExhausted: true }, { signin: { phase: 'failed', id: 'a' } });
  assert.doesNotMatch(m.text(), /额度|上号/);
  assert.ok(!m.find('xc:signin-ok')); // the notice of the pause is enough
  m.view = { ...m.view, pause: null };
  m.draw();
  assert.ok(m.find('xc:signin-ok'));
});

test('forecast follows portal wording and disappears with the snapshot or reading', async () => {
  const { cardWindows } = await import('../../../web/home.js');
  const time = new Date(2026, 11, 7, 20).getTime(), iso = m => new Date(time + m * 60000).toISOString();
  const quota = [{ seconds: 18000, remaining: 18, resetAt: iso(150) }, { seconds: 604800, remaining: 64, resetAt: iso(7200) }];
  const quotaForecast = { seconds: 18000, validUntil: iso(15), emptyAt: iso(60) };
  const card = { ...plus(), autoCandidate: true, endsAt: iso(12000), quotaUpdatedAt: iso(0), quotaValidUntil: iso(45), quota, quotaForecast };
  const show = (change, snap = {}, minute = 0) => {
    const view = { exclusiveAccounts: [{ ...card, ...change }], serverTime: iso(minute) };
    stampSnapshot({ view, connectionState: 'online', ...snap });
    return mount(view).text();
  };
  for (const [seconds, minutes] of [[18000, 30], [18000, 60], [604800, 300], [604800, 1440], [604800, 1450], [604800, 3000]]) {
    const change = { quotaForecast: { ...quotaForecast, seconds, emptyAt: iso(minutes) } };
    const forecast = cardWindows({ ...card, ...change }, time).find(w => w.seconds === seconds).forecast;
    const text = show(change);
    assert.ok(forecast && text.includes('照现在的速度，' + forecast), text);
    assert.equal(text.split('照现在的速度').length, 2);
  }
  for (const change of [{ quotaForecast: undefined }, { quotaError: '失败' }, { quotaValidUntil: iso(0) }, { autoCandidate: false },
    { signinLost: true }, { quota: [quota[0]] }, { quota: [quota[0], { ...quota[1], remaining: 0 }] }, { quota: [quota[0], { ...quota[1], resetAt: iso(-1) }] },
    { quotaForecast: { ...quotaForecast, emptyAt: iso(151) } }, { endsAt: iso(60) }]) assert.doesNotMatch(show(change), /照现在的速度/);
  for (const snap of [{ connectionState: 'reconnecting' }, { cached: true }, { stale: true }]) assert.doesNotMatch(show({}, snap), /照现在的速度/);
  assert.doesNotMatch(show({}, {}, 15), /照现在的速度/);
});

test('hiding a card drops revealed fields and stops code requests, keeping sign-in available', async () => {
  const m = mount({ exclusiveAccounts: [plus()] });
  await m.click('xc:eye');
  assert.match(m.text(), /pw-a/);
  calls = [];
  m.view = { exclusiveAccounts: [{ ...plus(), email: '独享账号 18DC', hideInfo: true, login: 'required' }] };
  m.draw();
  await settle();
  assert.match(m.text(), /独享账号 18DC/);
  assert.doesNotMatch(m.text(), /@|复制|密码|两步码|pw-a|761 983/);
  for (const control of ['eye', 'copy-email', 'copy-password', 'copy-code']) assert.equal(m.find('xc:' + control), undefined);
  assert.deepEqual(calls, []);
  await m.click('xc:login');
  assert.equal(calls[0][0], 'start_card_signin');
});
