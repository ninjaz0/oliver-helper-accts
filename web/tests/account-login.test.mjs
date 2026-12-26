import assert from 'node:assert/strict';
import { test } from 'node:test';
import { api, APIError } from '../api.js';
import { challengeHTML, methodPicker, bindMethods, createAccountLogin } from '../admin/account-login.js';
import { safeOAuthURL } from '../format.js';

const link = 'https://auth.openai.com/oauth/authorize?state=test&code_challenge=demo&code_challenge_method=S256&redirect_uri=http%3A%2F%2Flocalhost%3A1455%2Fauth%2Fcallback';
const device = 'https://auth.openai.com/codex/device';

test('method choice defaults to a link, JSON belongs only to the pool', () => {
  assert.doesNotMatch(methodPicker(), /import|JSON/);
  assert.match(methodPicker(true), /data-login-method="import"/);
  const buttons = ['pkce', 'device', 'import'].map((loginMethod) => ({
    dataset: { loginMethod }, classList: { toggle() {} },
    setAttribute(name, value) { this[name] = value; },
  }));
  const history = [];
  bindMethods({ querySelectorAll: () => buttons, querySelector: () => ({}) }, (...args) => history.push(args));
  assert.equal(buttons[0]['aria-pressed'], 'true');
  buttons[1].onclick();
  assert.equal(buttons[0]['aria-pressed'], 'false');
  assert.equal(buttons[1]['aria-pressed'], 'true');
  assert.deepEqual(history, [['pkce', '生成授权链接'], ['device', '获取设备码']]);
});

test('open and copy use a trusted URL for the selected challenge only', () => {
  assert.equal(safeOAuthURL(link, 'pkce'), link);
  assert.equal(safeOAuthURL(device, 'device'), device);
  assert.equal(safeOAuthURL(link, 'device'), '');
  for (const raw of [device, link.replace('https:', 'http:'), link.replace('auth.openai.com', 'other.example'),
    link.replace('authorize', 'other'), link.replace('S256', 'plain'), link.replace('1455', '1456'), link + '&state=other', link + '#fragment']) {
    assert.equal(challengeHTML({ method: 'pkce', authorizeUrl: raw }), '');
  }
  const html = challengeHTML({ method: 'pkce', authorizeUrl: link });
  assert.match(html, /rel="noopener noreferrer"/);
  assert.match(html, /autocomplete="off"/);
  assert.match(html, /id="account-login-submit"/);
  assert.doesNotMatch(html, /id="login-submit"/);
  assert.match(html, /提交完整地址/);
  const code = challengeHTML({ method: 'device', verificationUrl: device, userCode: 'ABCD<invalid>&' });
  assert.match(code, /ABCD&lt;invalid&gt;&amp;/);
  assert.doesNotMatch(code, /login-callback|<invalid>/);
});

test('login client separates the card endpoints, progress and scoped conflict details', async (t) => {
  const calls = [];
  t.mock.method(globalThis, 'fetch', async (path, opts) => {
    calls.push([path, opts.method, opts.body && JSON.parse(opts.body)]);
    if (path.endsWith('/cancel')) {
      return Response.json({ error: '已受理', reason: 'already_processing', unexpected: 'ignored' }, { status: 409 });
    }
    return Response.json({ status: 'pending' });
  });
  const start = { requestId: 'test', replaceFlowId: 'previous' };
  await api.authorizeExclusive('a/b', start);
  await api.startExclusivePKCE('a/b', start);
  const payload = { flowId: 'test', callbackUrl: 'local-test' };
  await api.completeExclusivePKCE('a/b', payload);
  await api.loginProgress('a/b');
  await api.lookupLogin('test');
  await assert.rejects(api.cancelLogin('a/b'), (e) => e.reason === 'already_processing' && !e.unexpected);
  assert.deepEqual(calls, [
    ['/api/admin/exclusive/a%2Fb/authorize', 'POST', start],
    ['/api/admin/exclusive/a%2Fb/pkce/start', 'POST', start],
    ['/api/admin/exclusive/a%2Fb/pkce/complete', 'POST', payload],
    ['/api/accounts/login/flows/a%2Fb', 'GET', undefined],
    ['/api/accounts/login/flows/lookup', 'POST', { requestId: 'test' }],
    ['/api/accounts/login/flows/a%2Fb/cancel', 'POST', {}],
  ]);
});

function createLoginHarness(t, initialSnapshot) {
  const priorDoc = globalThis.document;
  let currentSnap = initialSnapshot;
  let elements = new Map();
  let dmButtons = [];
  let methodButtons = [];
  let closes = 0;
  let refreshes = 0;
  const saves = [];
  let onCloseCb = null;
  let shown;
  let onRemoved;
  const toasts = [];

  const mkEl = (id, init = {}) => ({
    id,
    value: '',
    textContent: '',
    hidden: false,
    disabled: false,
    checked: false,
    isConnected: true,
    dataset: {},
    attrs: {},
    classList: { toggle() {} },
    setAttribute(k, v) { this.attrs[k] = v; },
    getAttribute(k) { return this.attrs[k]; },
    replaceChildren() {},
    focus() {},
    ...init,
  });

  const parseModal = (body, footer) => {
    elements = new Map();
    const html = body + footer;
    for (const [, id] of html.matchAll(/id="([^"]+)"/g)) {
      const mVal = html.match(new RegExp(`id="${id}"[^>]*value="([^"]*)"`));
      const checked = new RegExp(`id="${id}"[^>]*checked`).test(html);
      elements.set('#' + id, mkEl(id, { value: mVal ? mVal[1] : '', checked }));
    }
    methodButtons = Array.from(html.matchAll(/data-login-method="([^"]+)"/g), ([, loginMethod]) =>
      mkEl('', { dataset: { loginMethod } }));
    dmButtons = Array.from(html.matchAll(/aria-pressed="(true|false)"[^>]*data-dm="([^"]+)"/g), ([, pressed, dm]) =>
      mkEl('', { dataset: { dm }, attrs: { 'aria-pressed': pressed } }));
    const root = elements.get('#account-login');
    const stage = elements.get('#login-stage');
    if (!root) return;
    let stageHTML = '';
    Object.defineProperty(stage, 'innerHTML', {
      get: () => stageHTML,
      set: (v) => {
        stageHTML = v;
        for (const [, id] of v.matchAll(/id="([^"]+)"/g)) {
          if (!elements.has('#' + id)) elements.set('#' + id, mkEl(id));
        }
      },
    });
    const hintEl = mkEl('login-hint');
    root.querySelector = (sel) => {
      if (sel === '[data-login-hint]') return hintEl;
      if (sel === '[data-dm][aria-pressed="true"]') {
        return dmButtons.find((b) => b.attrs['aria-pressed'] === 'true') || dmButtons[0];
      }
      return elements.get(sel) || null;
    };
    root.querySelectorAll = (sel) => {
      if (sel === '[data-login-method]') return methodButtons;
      if (sel === '[data-dm]') return dmButtons;
      return [];
    };
  };

  globalThis.document = {
    querySelector: (sel) => elements.get(sel) || null,
    addEventListener() {},
    removeEventListener() {},
    visibilityState: 'visible',
  };
  t.after(() => { globalThis.document = priorDoc; });

  const openLogin = createAccountLogin({
    openModal(title, body, footer, opts = {}) {
      shown = { title, body };
      onCloseCb = opts.onClose || null;
      onRemoved = opts.onRemoved;
      parseModal(body, footer);
    },
    closeModal() {
      closes++;
      if (elements.get('#account-login')) elements.get('#account-login').isConnected = false;
      onCloseCb?.();
    },
    snapshot: () => currentSnap,
    refreshState: async () => { refreshes++; },
    toast(text) { toasts.push(text); },
    onSaved(result) { saves.push(result); },
  });

  return {
    saved: () => saves,
    shown: () => shown,
    removed: () => !!onRemoved?.(),
    toasts: () => toasts,
    dispatchButton: (m) => dmButtons.find((b) => b.dataset.dm === m),
    openLogin,
    $: (sel) => elements.get(sel),
    methodButton: (m) => methodButtons.find((b) => b.dataset.loginMethod === m),
    setSnapshot: (s) => { currentSnap = s; },
    stats: () => ({ closes, refreshes }),
  };
}

test('re-login omits unchanged metadata, handles import 404 deletion and cancel target_changed', async (t) => {
  const account = { id: 'acc-1', label: '原始备注', proxyUrl: 'http://proxy.test:8080', dispatchMode: 'lease' };
  const h = createLoginHarness(t, { accountLoginFlows: true, accounts: [account] });
  const starts = [];
  t.mock.method(api, 'startPKCE', async (body) => {
    starts.push(body);
    return {
      flowId: 'flow-1', method: 'pkce', status: 'pending',
      authorizeUrl: link, expiresAt: '2027-01-01T00:00:00Z',
    };
  });
  t.mock.method(api, 'cancelLogin', async () => ({
    status: 'cancelled', reason: 'target_changed', error: '原账号配置已变更',
  }));

  h.openLogin({ account });
  await h.$('#login-start').onclick();
  assert.equal(starts.length, 1);
  // Unchanged label/proxy/dispatchMode must be sent empty so concurrent edits are preserved.
  assert.equal(starts[0].label, '');
  assert.equal(starts[0].proxyUrl, '');
  assert.equal(starts[0].dispatchMode, '');
  assert.equal(starts[0].reauthAccountId, 'acc-1');

  // Cancel returns target_changed while account still exists with updated metadata -> reloads form, does not close.
  h.setSnapshot({ accountLoginFlows: true, accounts: [{ ...account, label: '同事改过的新备注' }] });
  await h.$('#login-cancel').onclick();
  assert.equal(h.stats().refreshes, 1);
  assert.equal(h.stats().closes, 0);
  assert.equal(h.$('#ob-label').value, '同事改过的新备注');

  // Now test JSON import receiving 404 after another admin deleted the account -> refreshes and closes modal.
  t.mock.method(api, 'importAccounts', async () => {
    h.setSnapshot({ accountLoginFlows: true, accounts: [] });
    throw new APIError('账号已删除', 404);
  });
  h.methodButton('import').onclick();
  h.$('#imp-payload').value = '{"tokens":{"refresh_token":"rt"}}';
  await h.$('#login-start').onclick();
  assert.ok(h.stats().refreshes >= 2);
  assert.equal(h.stats().closes, 1);
});

test('a refresh keeps edits and takes over only what someone else changed', async (t) => {
  const account = { id: 'acc-1', label: '原始备注', proxyUrl: 'http://proxy.test:8080', dispatchMode: 'share' };
  const h = createLoginHarness(t, { accountLoginFlows: true, accounts: [account] });
  let error;
  const sent = [];
  t.mock.method(api, 'importAccounts', async (body) => { sent.push(body); throw error; });
  h.openLogin({ account });
  h.methodButton('import').onclick();
  h.$('#imp-payload').value = '{"refresh_token":"rt"}';
  h.$('#ob-label').value = '我的备注';
  h.$('#ob-proxy').value = 'http://mine.test:1';

  error = new APIError('该账号正在导入，请稍后刷新列表', 409);
  await h.$('#login-start').onclick();
  assert.equal(h.$('#ob-label').value, '我的备注');
  assert.equal(h.$('#ob-proxy').value, 'http://mine.test:1');

  // Now the proxy really changed. The label is still the operator's own.
  h.setSnapshot({ accountLoginFlows: true, accounts: [{ ...account, proxyUrl: 'http://colleague.test:2' }] });
  await h.$('#login-start').onclick();
  assert.equal(h.$('#ob-label').value, '我的备注');
  assert.equal(h.$('#ob-proxy').value, 'http://colleague.test:2');
  await h.$('#login-start').onclick();
  assert.deepEqual(sent.map((b) => [b.label, b.proxyUrl]), [
    ['我的备注', 'http://mine.test:1'], ['我的备注', 'http://mine.test:1'], ['我的备注', '']]);
  assert.equal(h.stats().closes, 0);
});

test('a hidden change of the proxy login replaces the draft', async (t) => {
  const account = { id: 'acc-1', label: '备注', proxyUrl: 'http://proxy.test:8080', proxyRev: 'one', dispatchMode: 'share' };
  const h = createLoginHarness(t, { accountLoginFlows: true, accounts: [account] });
  const sent = [];
  t.mock.method(api, 'importAccounts', async (body) => { sent.push(body); throw new APIError('冲突', 409); });
  h.openLogin({ account });
  h.methodButton('import').onclick();
  h.$('#imp-payload').value = '{"refresh_token":"rt"}';
  h.$('#ob-proxy').value = 'http://mine.test:1';
  h.setSnapshot({ accountLoginFlows: true, accounts: [{ ...account, proxyRev: 'two' }] });
  await h.$('#login-start').onclick();
  assert.equal(h.$('#ob-proxy').value, 'http://proxy.test:8080');
  await h.$('#login-start').onclick();
  assert.deepEqual(sent.map((b) => b.proxyUrl), ['http://mine.test:1', '']);
});

for (const way of ['answered', 'answer lost', 'other settings']) {
  test(`replacing a flow · ${way}`, async (t) => {
    const account = { id: 'acc-1', label: '原始备注', proxyUrl: '', dispatchMode: 'share' };
    const h = createLoginHarness(t, { accountLoginFlows: true, accounts: [account] });
    const changed = way !== 'other settings';
    const flow = { flowId: 'flow-1', method: 'pkce', status: 'pending', expiresAt: '2027-01-01T00:00:00Z' };
    let cancels = 0;
    let reads = 0;
    t.mock.method(api, 'startPKCE', async () => ({ ...flow, authorizeUrl: link }));
    t.mock.method(api, 'startDeviceLogin', async () => {
      if (changed) h.setSnapshot({ accountLoginFlows: true, accounts: [{ ...account, label: '新备注' }] });
      if (way === 'answer lost') throw new APIError('网络中断');
      throw new APIError('原授权不可用', 409, { reason: changed ? 'target_changed' : 'flow_changed' });
    });
    t.mock.method(api, 'lookupLogin', async () => (
      { flowId: 'flow-2', method: 'device', status: 'failed', reason: 'target_changed', error: '原授权不可用' }));
    t.mock.method(api, 'cancelLogin', async () => { cancels++; return { status: 'cancelled' }; });
    t.mock.method(api, 'loginProgress', async () => { reads++; return flow; });
    h.openLogin({ account });
    await h.$('#login-start').onclick();
    await h.$('#login-switch').onclick();
    await new Promise((done) => setImmediate(done));
    assert.equal(cancels, 0); // the other login may still be in use
    assert.equal(h.$('#account-login-error').textContent, '原授权不可用');
    assert.equal(h.$('#login-config').hidden, !changed);
    assert.equal(h.$('#login-stage').hidden, changed);
    assert.equal(reads, changed ? 0 : 1);
    assert.equal(h.$('#ob-label').value, changed ? '新备注' : '原始备注');
    h.$('#login-close').onclick(); // stops the progress timer
    assert.equal(cancels, changed ? 0 : 1);
  });
}

for (const lost of [false, true]) {
  test(`a login that completed while it was being replaced counts${lost ? ', also if the answer was lost' : ''}`, async (t) => {
    const account = { id: 'acc-1', label: '备注', proxyUrl: '', dispatchMode: 'share' };
    const h = createLoginHarness(t, { accountLoginFlows: true, accounts: [account] });
    t.mock.method(api, 'startPKCE', async () => ({
      flowId: 'flow-1', method: 'pkce', status: 'pending', authorizeUrl: link, expiresAt: '2027-01-01T00:00:00Z' }));
    t.mock.method(api, 'startDeviceLogin', async () => {
      throw lost ? new APIError('网络中断') : new APIError('原授权已处理', 409, { reason: 'flow_changed' });
    });
    t.mock.method(api, 'lookupLogin', async () => (
      { flowId: 'flow-2', method: 'device', status: 'failed', reason: 'flow_changed', error: '原授权已处理' }));
    t.mock.method(api, 'loginProgress', async (id) => ({ flowId: id, method: 'pkce', status: 'completed', accountId: 'acc-1' }));
    h.openLogin({ account });
    await h.$('#login-start').onclick();
    await h.$('#login-switch').onclick();
    await new Promise((done) => setImmediate(done));
    assert.deepEqual(h.saved(), [{ card: undefined, accountId: 'acc-1' }]);
  });
}

const expired = { id: 'card-1', email: 'long.address@example.test', status: 'expired', canMove: true };
const pools = [{ id: 'p1', name: '主池' }, { id: 'p2', name: '<b>备用</b>' }];

function secure(t) {
  const prior = globalThis.window;
  globalThis.window = { ...prior, isSecureContext: true, location: { protocol: 'https:' } };
  t.after(() => { globalThis.window = prior; });
}

async function copies(h, t) {
  const written = [];
  const prior = Object.getOwnPropertyDescriptor(globalThis, 'navigator');
  Object.defineProperty(globalThis, 'navigator', { configurable: true, value: { clipboard: { writeText: async (text) => { written.push(text); } } } });
  const button = h.$('#move-copy');
  button.querySelector = () => null;
  button.isConnected = false; // no words on the button in this test
  await button.onclick({ currentTarget: button });
  Object.defineProperty(globalThis, 'navigator', prior);
  assert.deepEqual(written, [expired.email]);
}

test('a move sends the pool and the mode, and only what the administrator chose', async (t) => {
  secure(t);
  const h = createLoginHarness(t, { accountLoginFlows: true, exclusiveAccounts: [expired], accounts: [], pools });
  const starts = [];
  t.mock.method(api, 'startMoveToPool', async (id, body) => {
    starts.push([id, body]);
    return { flowId: 'flow-1', method: body.method, status: 'pending', authorizeUrl: link, verificationUrl: device, userCode: 'CODE', expiresAt: '2027-01-01T00:00:00Z' };
  });
  t.mock.method(api, 'loginProgress', async (id) => ({ flowId: id, method: 'device', status: 'completed', accountId: 'acc-new' }));
  h.openLogin({ card: expired, move: true });
  const { title, body } = h.shown();
  assert.equal(title, '转入号池');
  assert.match(body, /long.address@example.test[^]*复制邮箱/);
  await copies(h, t);
  assert.match(body, /<option value="p1">主池<[^]*&lt;b&gt;备用/);
  assert.doesNotMatch(body, /<b>|ob-label|ob-proxy|JSON|密码|type="number"|checkbox/);
  h.$('#move-pool').value = 'p2';
  h.dispatchButton('lease').onclick();
  h.dispatchButton('share').setAttribute('aria-pressed', 'false');
  await h.$('#login-start').onclick();
  assert.equal(starts[0][0], 'card-1');
  const { requestId, ...sent } = starts[0][1];
  assert.match(requestId, /^[0-9a-f]{32}$/);
  assert.deepEqual(sent, { poolId: 'p2', dispatchMode: 'lease', replaceFlowId: '', method: 'pkce' });
  await h.$('#login-switch').onclick();
  assert.equal(starts[1][1].method, 'device');
  assert.equal(starts[1][1].replaceFlowId, 'flow-1');
  h.$('#login-close').onclick();
});

test('a move that worked leads to the new account, one that did not says why', async (t) => {
  secure(t);
  for (const failed of [false, true]) {
    const h = createLoginHarness(t, { accountLoginFlows: true, exclusiveAccounts: [expired], accounts: [], pools });
    t.mock.method(api, 'startMoveToPool', async () => ({ flowId: 'flow-1', method: 'pkce', status: 'pending', authorizeUrl: link, expiresAt: '2027-01-01T00:00:00Z' }));
    t.mock.method(api, 'completeExclusivePKCE', async () => failed
      ? { flowId: 'flow-1', method: 'pkce', status: 'completing' } : { flowId: 'flow-1', method: 'pkce', status: 'completed', accountId: 'acc-new' });
    t.mock.method(api, 'loginProgress', async () => ({ flowId: 'flow-1', method: 'pkce', status: 'failed', reason: 'not_moved', error: '这个账号现在是<免费版>。' }));
    t.mock.timers.enable({ apis: ['setTimeout'] });
    h.openLogin({ card: expired, move: true });
    await h.$('#login-start').onclick();
    h.$('#login-callback').value = 'http://localhost:1455/auth/callback?code=a&state=b';
    h.$('#account-login-submit').onsubmit({ preventDefault() {} });
    await new Promise((done) => setImmediate(done));
    t.mock.timers.tick(6000);
    await new Promise((done) => setImmediate(done));
    t.mock.timers.reset();
    if (!failed) {
      assert.deepEqual(h.saved(), [{ accountId: 'acc-new', moved: true }]);
      continue;
    }
    assert.deepEqual(h.saved(), []);
    assert.equal(h.shown().title, '没有转入号池');
    assert.match(h.shown().body, /long.address@example.test[^]*这个账号现在是&lt;免费版&gt;。/);
    await copies(h, t);
    h.$('#move-done').onclick();
  }
});

test('a pool that is gone is taken off the list, and without any there is nothing to choose', async (t) => {
  secure(t);
  const h = createLoginHarness(t, { accountLoginFlows: true, exclusiveAccounts: [expired], accounts: [], pools: [] });
  h.openLogin({ card: expired, move: true });
  assert.equal(h.shown(), undefined);
  h.setSnapshot({ accountLoginFlows: true, exclusiveAccounts: [expired], accounts: [], pools });
  h.openLogin({ card: expired, move: true });
  t.mock.method(api, 'startMoveToPool', async () => {
    h.setSnapshot({ accountLoginFlows: true, exclusiveAccounts: [expired], accounts: [], pools: pools.slice(1) });
    throw new APIError('这个号池已经不在了，请另选一个', 409, { reason: 'target_changed' });
  });
  h.$('#move-pool').value = 'p1';
  await h.$('#login-start').onclick();
  assert.equal(h.$('#account-login-error').textContent, '这个号池已经不在了，请另选一个');
  assert.doesNotMatch(h.$('#move-pool').innerHTML, /主池/);
  assert.equal(h.$('#login-config').hidden, false);
});

const settle = () => new Promise((done) => setImmediate(done));

test('the list knows of a move before its progress was read', async (t) => {
  secure(t);
  const before = { accountLoginFlows: true, exclusiveAccounts: [expired], accounts: [], pools };
  const flow = { flowId: 'flow-1', method: 'device', verificationUrl: device, userCode: 'CODE', expiresAt: '2027-01-01T00:00:00Z' };
  t.mock.method(api, 'startMoveToPool', async () => ({ ...flow, status: 'pending' }));
  let answer, asked = 0, slow = Promise.resolve();
  t.mock.method(api, 'loginProgress', async () => { asked++; await slow; return { flowId: 'flow-1', method: 'device', ...answer }; });

  const h = createLoginHarness(t, before);
  h.openLogin({ card: expired, move: true });
  assert.equal(h.removed(), false, 'nothing has begun, so somebody else did it');
  h.methodButton('device').onclick();
  await h.$('#login-start').onclick();
  h.setSnapshot({ ...before, exclusiveAccounts: [] });
  answer = { status: 'completing' };
  assert.equal(h.removed(), true, 'the dialog stays and asks');
  await settle();
  assert.deepEqual([h.saved(), h.stats().closes, h.toasts()], [[], 0, []]);
  // The list comes again and again. It must not start a slow question over.
  answer = { status: 'completed', accountId: 'acc-new' };
  let arrives;
  slow = new Promise((done) => { arrives = done; });
  asked = 0;
  assert.deepEqual([h.removed(), h.removed(), h.removed()], [true, true, true]);
  assert.equal(asked, 1);
  arrives();
  await settle();
  await settle();
  assert.deepEqual(h.saved(), [{ accountId: 'acc-new', moved: true }]);
  assert.deepEqual(h.toasts(), []);

  // Somebody else deleted the card meanwhile.
  const other = createLoginHarness(t, before);
  other.openLogin({ card: expired, move: true });
  other.methodButton('device').onclick();
  await other.$('#login-start').onclick();
  other.setSnapshot({ ...before, exclusiveAccounts: [] });
  answer = { status: 'cancelled', reason: 'target_changed', error: '账号已删除，请刷新列表' };
  assert.equal(other.removed(), true);
  await settle();
  await settle();
  assert.deepEqual([other.saved(), other.stats().closes, other.toasts()], [[], 1, ['账号已移除，已关闭相关窗口。']]);

  // Any other sign-in keeps to the rule: the dialog closes.
  const plain = createLoginHarness(t, before);
  plain.openLogin({ card: { ...expired, status: 'pending' } });
  assert.equal(plain.removed(), false);
  plain.$('#login-close').onclick();
});

test('a device code that did not lead to a move is not cancelled as well', async (t) => {
  secure(t);
  const h = createLoginHarness(t, { accountLoginFlows: true, exclusiveAccounts: [expired], accounts: [], pools });
  t.mock.method(api, 'startMoveToPool', async () => ({ flowId: 'flow-1', method: 'device', status: 'pending', verificationUrl: device, userCode: 'CODE', expiresAt: '2027-01-01T00:00:00Z' }));
  t.mock.method(api, 'loginProgress', async () => ({ flowId: 'flow-1', method: 'device', status: 'failed', reason: 'not_moved', error: '这个账号现在是免费版。' }));
  const cancelled = [];
  t.mock.method(api, 'cancelLogin', async (id) => { cancelled.push(id); throw new APIError('当前授权已不能取消', 409); });
  t.mock.timers.enable({ apis: ['setTimeout'] });
  h.openLogin({ card: expired, move: true });
  h.methodButton('device').onclick();
  await h.$('#login-start').onclick();
  t.mock.timers.tick(2500);
  await settle();
  await settle();
  t.mock.timers.reset();
  assert.equal(h.shown().title, '没有转入号池');
  assert.deepEqual([cancelled, h.toasts()], [[], []]);
  h.$('#move-done').onclick();
});
