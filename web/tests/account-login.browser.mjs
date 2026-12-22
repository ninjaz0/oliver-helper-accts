// Optional isolated UI regression. Requires playwright-core and its Chromium
// or CHROMIUM_PATH. All requests are fulfilled in memory, no account needed.
import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import { createRequire } from 'node:module';
const { chromium } = createRequire(import.meta.url)('playwright-core');
const browser = await chromium.launch({ executablePath: process.env.CHROMIUM_PATH });
const errors = [];
const example = { id: 'exclusive', status: 'pending', email: 'demo@example.test', createdAt: new Date().toISOString(),
  endsAt: new Date(Date.now() + 86400000).toISOString() };
const state = { role: 'platform', accountLoginFlows: true, summary: {}, tenants: [], pools: [], devices: [],
  auditLogs: [], tokenEvents: [], grants: [], swapRequests: [], serverTime: new Date().toISOString(),
  exclusiveAccounts: [example, { ...example, id: 'relogin', status: 'needs_relogin' }],
  accounts: [{ label: 'Pool', id: 'pool', mode: 'needs_relogin', dispatchMode: 'share', refreshOwner: 'server' }] };

async function scenario(entry, method, fault = '') {
  const page = await browser.newPage({ viewport: { width: method === 'pkce' || entry === 'new' ? 320 : 1200, height: 820 } });
  page.setDefaultTimeout(4500);
  const calls = [];
  const exclusive = ['new', 'continue', 'reauth'].includes(entry);
  const target = { new: 'created', continue: 'exclusive', reauth: 'relogin' }[entry];
  const prefix = exclusive ? `/api/admin/exclusive/${target}` : '/api/accounts/login';
  const start = prefix + (method === 'pkce' ? '/pkce/start' : exclusive ? '/authorize' : '/device/start');
  let completed = false, reads = 0, flowId = 'test';
  const deferred = Promise.withResolvers();
  const started = Promise.withResolvers();
  const cancelled = Promise.withResolvers();
  page.on('pageerror', (e) => errors.push(e.message));
  page.on('popup', () => errors.push('unexpected popup'));
  page.on('dialog', (dialog) => dialog.dismiss());
  await page.route('**/*', async (route) => {
    const req = route.request();
    const url = new URL(req.url());
    if (url.origin !== 'https://admin.test') { errors.push('external navigation'); return route.abort(); }
    const path = url.pathname;
    if (!path.startsWith('/api/')) {
      const asset = path === '/admin/' ? '/admin/index.html' : path;
      const contentType = { '.css': 'text/css', '.html': 'text/html', '.js': 'text/javascript', '.svg': 'image/svg+xml' }[asset.slice(asset.lastIndexOf('.'))];
      return route.fulfill({ contentType, body: await readFile(new URL('..' + asset, import.meta.url)) });
    }
    const send = (json, status = 200) => route.fulfill({ json, status });
    if (path === '/api/state') return send(state);
    if (!/^\/api\/(accounts\/(login\/|import)|admin\/exclusive)/.test(path)) return send({});
    const data = req.postDataJSON();
    calls.push({ path, data });
    if (path === '/api/admin/exclusive') return send({ id: target }, 201);
    if (path === '/api/accounts/import') { completed = true; return send({ imported: [{ accountId: 'pool' }], failed: [] }); }
    if (fault === 'late' && path === start) { started.resolve(); await deferred.promise; }
    if (fault === 'recovery' && path === start) {
      if (calls.filter((call) => call.path === start).length === 1) return route.abort();
      flowId = 'new';
    }
    const flow = { flowId, method, status: 'pending', expiresAt: new Date(Date.now() + 600000).toISOString() };
    if (path === '/api/accounts/login/flows/lookup') return send(flow);
    if (path === '/api/accounts/login/flows/test/cancel') {
      cancelled.resolve();
      return send({ ...flow, status: 'cancelled', ok: true });
    }
    if (fault === 'recovery' && path === '/api/accounts/login/device/start') {
      return send({ reason: 'start_failed', error: '暂时无法获取设备码' }, 502);
    }
    if (fault === 'other-tab' && path === start) return send({ reason: 'flow_busy', error: '已有授权', flow }, 409);
    if (path === start) return send({ ...flow, ...(method === 'pkce'
      ? { authorizeUrl: 'https://auth.openai.com/oauth/authorize?redirect_uri=http%3A%2F%2Flocalhost%3A1455%2Fauth%2Fcallback&code_challenge=sample&code_challenge_method=S256&state=example' }
      : { verificationUrl: 'https://auth.openai.com/codex/device', userCode: 'DEMO' }) });
    if (path === prefix + '/pkce/complete') {
      if (!data.callbackUrl.includes('state=example')) return send({ reason: 'callback_mismatch', error: '请核对原标签页' }, 400);
      completed = true;
      if (fault === 'recovery') return route.abort();
      return exclusive ? send({ ...flow, status: 'completing' }, 202) : send({ ok: true, accountId: 'pool' });
    }
    if (path === '/api/accounts/login/flows/' + flowId) {
      if (fault === 'offline' && ++reads <= 3) return send({ error: 'network' }, 503);
      if (method === 'device') completed = true;
      return send(completed ? { ...flow, status: 'completed', accountId: target || 'pool' } : flow);
    }
    errors.push('unexpected route ' + path);
    return send({}, 404);
  });
  try {
    await page.goto('https://admin.test/admin/');
    if (['new', 'add'].includes(entry)) {
      await page.click('#btn-primary-cta');
      await page.click(exclusive ? '#add-exclusive' : '#add-pool');
    } else {
      await page.locator('#sidebar-nav [data-tab="accounts"]').dispatchEvent('click');
      await page.click(exclusive ? `[data-exclusive="authorize"][data-id="${target}"]` : '[data-acc-reauth]');
    }
    const selector = (m) => page.locator(`[data-login-method="${m}"]`);
    assert.equal(await selector('pkce').getAttribute('aria-pressed'), 'true');
    assert.equal(await selector('import').count(), exclusive ? 0 : 1);
    await selector('device').click();
    await selector(method).click();
    if (entry === 'new') {
      await page.fill('#exclusive-line', 'demo@example.test----test-only-pass----JBSWY3DPEHPK3PXP');
      assert.equal(await page.textContent('#exclusive-submit'), method === 'pkce' ? '保存并生成授权链接' : '保存并获取设备码');
    }
    if (method === 'import') await page.fill('#imp-payload', '{"dummy":1}');
    assert.equal(calls.length, 0);
    await page.click(entry === 'new' ? '#exclusive-submit' : '#login-start');
    if (fault === 'late') {
      await started.promise;
      await page.click('#modal-close');
      await page.click('#btn-primary-cta');
      await page.click('#add-pool');
      deferred.resolve();
      await Promise.race([cancelled.promise, page.waitForSelector('#login-open', { timeout: 2500 })]);
      assert.equal(await page.locator('#login-start').isVisible(), true);
      assert.equal(await page.locator('#login-open').count(), 0);
      console.log('ok delayed start cancelled without touching next dialog');
      return;
    }
    if (fault === 'other-tab') {
      await page.waitForSelector('#login-restart');
      await page.click('#login-close');
      await page.waitForSelector('#modal[open]', { state: 'detached' });
      assert.equal(calls.length, 1);
      console.log('ok closing conflict keeps original authorization');
      return;
    }
    if (fault === 'recovery') {
      await page.waitForSelector('#login-restart');
      assert.equal(calls[1].data.requestId, calls[0].data.requestId);
      assert.equal(await page.locator('#login-open').count(), 0);
      await page.click('#login-restart');
    }
    if (method !== 'import') {
      await page.waitForSelector('#login-open');
      const first = calls.at(-1);
      assert.equal(first.path, start);
      assert.ok(first.data.requestId);
      assert.equal(first.data.reauthAccountId, exclusive ? undefined : entry === 'pool' ? 'pool' : '');
      assert.ok(!first.data.line && !first.data.password && !first.data.totpSecret);
      assert.ok(await page.locator('#modal-body').evaluate((el) => el.scrollWidth <= el.clientWidth + 1));
      if (fault === 'recovery') {
        assert.equal(first.data.replaceFlowId, 'test');
        const original = await page.getAttribute('#login-open', 'href');
        await page.click('#login-switch');
        await page.getByText('暂时无法获取设备码').waitFor();
        assert.equal(await page.getAttribute('#login-open', 'href'), original);
        assert.equal(calls.find((call) => call.path.endsWith('/device/start')).data.replaceFlowId, 'new');
      }
      if (fault === 'offline') {
        for (let i = 0; i < 3; i++) {
          const read = page.waitForResponse((r) => r.url().endsWith('/flows/test'));
          await page.evaluate(() => document.dispatchEvent(new Event('visibilitychange')));
          await (await read).finished();
          await page.evaluate(() => new Promise(requestAnimationFrame));
        }
        await page.waitForSelector('#login-read');
        assert.ok(!calls.some((c) => c.path.endsWith('/cancel')));
        await page.click('#login-read');
        await page.waitForSelector('#login-open');
      }
      if (method === 'pkce') {
        const url = 'http://localhost:1455/auth/callback?code=test&state=';
        await page.fill('#login-callback', url + 'wrong');
        await page.click('#account-login-submit button');
        await page.waitForSelector('#account-login-error:visible');
        assert.equal(await page.inputValue('#login-callback'), '');
        await page.fill('#login-callback', url + 'example');
        await page.click('#account-login-submit button');
      }
      if (method === 'device' || exclusive) {
        if (method === 'pkce') await page.getByText(/正在处理授权/).waitFor();
        await page.evaluate(() => document.dispatchEvent(new Event('visibilitychange')));
      }
    }
    await page.waitForSelector('#modal[open]', { state: 'detached' });
    assert.ok(completed);
    assert.equal(calls.filter((c) => c.path === '/api/admin/exclusive').length, entry === 'new' ? 1 : 0);
    assert.equal(calls.filter((c) => c.path === start).length, method === 'import' ? 0 : fault === 'recovery' ? 2 : 1);
    if (method === 'import') assert.equal(calls[0].data.reauthAccountId, entry === 'pool' ? 'pool' : '');
    if (fault === 'recovery') assert.equal(calls.filter((call) => call.path.endsWith('/pkce/complete')).length, 2);
    assert.deepEqual(errors, []);
    console.log('ok', entry, method, fault);
  } catch (err) {
    console.error(entry, method, calls.map((c) => c.path), errors, await page.locator('#modal').innerText());
    throw err;
  } finally { await page.close(); }
}

try {
  for (const entry of ['new', 'continue', 'reauth', 'add', 'pool']) {
    for (const method of ['pkce', 'device']) await scenario(entry, method);
    if (['add', 'pool'].includes(entry)) await scenario(entry, 'import');
  }
  for (const fault of ['recovery', 'offline', 'late', 'other-tab']) await scenario('pool', 'pkce', fault);
  assert.deepEqual(errors, []);
} finally { await browser.close(); }
