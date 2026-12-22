import assert from 'node:assert/strict';
import { test } from 'node:test';
import { api } from '../api.js';
import { challengeHTML, methodPicker, bindMethods } from '../admin/account-login.js';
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
