// Optional offline browser test. Set STATUS_SHOTS to save screenshots.
import { test, before, after } from 'node:test';
import assert from 'node:assert/strict';
import { createRequire } from 'node:module';
import { readFile } from 'node:fs/promises';

let browser;
before(async () => {
  const engine = createRequire(import.meta.url)('playwright-core').chromium;
  browser = await engine.launch({ executablePath: process.env.PW_EXECUTABLE });
});
after(() => browser?.close());

async function shot(page, name) {
  assert.equal(await page.evaluate(() => document.documentElement.scrollWidth > innerWidth), false);
  if (process.env.STATUS_SHOTS) await page.screenshot({ path: process.env.STATUS_SHOTS + '/' + name + '.png', animations: 'disabled' });
}

const later = hours => new Date(Date.now() + hours * 3600000).toISOString();
// TestIncidentMessages compares every one of these strings to the Go matcher.
const messages = JSON.parse(await readFile(new URL('../../internal/openaistatus/testdata/messages.json', import.meta.url)));
function incident(title = 'Codex on web is unavailable') {
  const { key, level, text, compactText } = messages.find(m => m.title === title);
  return { id: 'demo', revision: 1, kind: 'incident', action: 'openai_status', scope: key === 'chatgpt_login' ? key : 'codex',
    level, text, compactText, expiresAt: later(0.05) };
}

async function open(t, admin) {
  const page = await browser.newPage({ viewport: { width: 1120, height: 760 }, reducedMotion: 'reduce', offline: true, serviceWorkers: 'block' });
  await page.addInitScript(() => Object.defineProperty(navigator, 'onLine', { value: true }));
  page.setDefaultTimeout(6000);
  const errors = [], posts = [];
  page.on('pageerror', e => errors.push(e.message));
  t.after(async () => { await page.close(); assert.deepEqual(errors, []); });
  const state = { role: admin ? 'platform' : 'tenant', tenantId: 't', summary: {}, grants: [], accounts: [], pools: [],
    tenants: [{ id: 't', name: '林', userKind: 'exclusive', maxDevices: 3 }],
    devices: [{ id: 'd', name: 'MacBook Air', tenantId: 't', status: 'active', online: true, hosting: true, exclusiveCurrentId: 'a' }],
    exclusiveAccounts: [{ id: 'a', tenantId: 't', status: 'assigned', email: 'lin@example.com', planType: 'plus', endsAt: later(395),
      quotaValidUntil: later(1), quota: [{ seconds: 18000, remaining: 78, resetAt: later(3) }, { seconds: 604800, remaining: 52, resetAt: later(80) }] }],
    banners: [incident()] };
  const data = { audience: 'off', revision: 0, checkedAt: later(0) };
  await page.route('**/*', async route => {
    const req = route.request(), url = new URL(req.url()), path = url.pathname;
    if (url.origin !== 'https://status.test') { errors.push(url.origin); return route.abort(); }
    if (path === '/' || path === '/admin/' || /^\/(admin\/)?[a-z-]+\.(js|css|svg)$/.test(path)) {
      const file = path.endsWith('/') ? path + 'index.html' : path;
      return route.fulfill({ body: await readFile(new URL('..' + file, import.meta.url)),
        contentType: file.endsWith('.js') ? 'text/javascript' : file.endsWith('.css') ? 'text/css' : file.endsWith('.svg') ? 'image/svg+xml' : 'text/html' });
    }
    if (path === '/api/admin/openai-status') {
      if (req.method() === 'POST') {
        const change = req.postDataJSON();
        posts.push(change);
        assert.equal(change.revision, data.revision++);
        if (change.action === 'audience') Object.assign(data, { audience: change.audience, official: incident() });
        if (change.action === 'publish') data.manual = { ...change, id: 'manual', expiresAt: later(1) };
        if (change.action === 'end') delete data.manual;
        if (change.action === 'hide') data.hidden = true;
      }
      return route.fulfill({ json: data });
    }
    const buckets = Array.from({ length: 7 }, (_, i) => new Date(Date.now() + (i - 6) * 86400000 + 28800000).toISOString().slice(0, 10));
    const json = {
      '/api/state': { ...state, serverTime: later(0) },
      '/api/usage/report': { by: 'device', summary: {}, breakdown: [], daily: buckets.map((bucket, i) => ({ bucket, formal: { observedTotal: [24,41,31,53,37,48,22][i] * 10000 } })) },
      '/api/usage/devices': { devices: [] },
      '/api/shop/wallet': { wallet: { cash: 8600, bonus: 0 }, entries: [], topups: [] },
    }[path];
    return route.fulfill({ json: json || { items: [], orders: [], products: [], total: 0, alerts: [] } });
  });
  await page.goto('https://status.test/' + (admin ? 'admin/' : ''));
  return { page, state, data, posts };
}

test('portal draws one line, replaces it on refresh and drops stale notices', async t => {
  const { page, state } = await open(t, false);
  const line = page.locator('#portal-banners a');
  await line.waitFor();
  await page.locator('.figure').first().waitFor();
  assert.equal(await line.getAttribute('href'), 'https://status.openai.com/');
  await shot(page, 'portal');
  state.banners = [incident('Delayed sign-in verification in ChatGPT')];
  await page.click('#btn-portal-refresh');
  await page.waitForSelector('.bulletin--degraded');
  await page.emulateMedia({ colorScheme: 'dark' });
  await shot(page, 'dark');
  await page.setViewportSize({ width: 390, height: 900 });
  await page.emulateMedia({ colorScheme: 'light' });
  await shot(page, 'mobile');
  const pending = Promise.withResolvers(), resume = Promise.withResolvers();
  await page.route('**/api/state', async route => {
    pending.resolve();
    await resume.promise;
    await route.fallback();
  }, { times: 1 });
  await page.click('#btn-portal-refresh');
  await pending.promise;
  await page.evaluate(() => window.dispatchEvent(new Event('offline')));
  await line.waitFor({ state: 'detached' });
  resume.resolve();
  await page.waitForSelector('#btn-portal-refresh:enabled');
  assert.equal(await line.count(), 0, 'late response restored an offline incident');
  state.banners = [];
  await page.click('#btn-portal-refresh');
  await page.setViewportSize({ width: 1120, height: 760 });
  await shot(page, 'empty');
});

test('admin sets audience, previews, publishes and ends, then hides only the official incident', async t => {
  const { page, data, posts } = await open(t, true);
  await page.click('#sidebar-nav [data-tab=devices]');
  await page.click('#sub-nav [data-tab=announcements]');
  const act = name => page.click('[data-incident=' + name + ']');
  const save = async () => {
    await page.locator('#incident-save').focus();
    await page.keyboard.press('Enter');
    await page.waitForSelector('#incident-save', { state: 'detached' });
  };
  await page.waitForSelector('[data-incident=audience]');
  await shot(page, 'off');
  await act('audience');
  await page.check('input[value=insiders]');
  await save();
  await page.waitForSelector('[data-incident=hide]');
  await shot(page, 'admin');
  await act('publish');
  await page.fill('#incident-form input[name=text]', 'Codex 部分请求可能失败，请稍后再试');
  await shot(page, 'edit');
  await save();
  await page.waitForSelector('[data-incident=end]');
  await shot(page, 'manual');
  await act('publish');
  assert.equal(await page.inputValue('select[name=minutes]'), '0');
  await page.fill('#incident-form input[name=text]', '部分请求变慢');
  await save();
  await act('end');
  await save();
  await act('hide');
  await save();
  await page.waitForSelector('[data-incident=restore]');
  assert.deepEqual(posts.map(p => p.action), ['audience', 'publish', 'publish', 'end', 'hide']);
  assert.equal(posts[1].minutes, 60);
  assert.equal(posts[2].id, 'manual');
  assert.equal(posts[2].minutes, 0);
  assert.equal(posts[4].id, 'demo');
  Object.assign(data, { problem: '暂时读不到 OpenAI 状态页', nextAt: later(.1), official: null });
  await page.click('#btn-refresh');
  await page.waitForSelector('.incident-error');
  await shot(page, 'error');
});

test('shared banner orders both kinds, delegates only the announcement and expires without a poll', async t => {
  const { page } = await open(t, false);
  await page.waitForSelector('#portal-banners a');
  await page.locator('.figure').first().waitFor();
  const announcement = { id: 'notice', revision: 3, kind: 'announcement', action: 'detail', level: 'normal',
    text: '今晚 23:00 进行维护，预计持续 10 分钟', dismissible: true, expiresAt: later(1) };
  // Exercise the shared renderer with a stand-in for the announcement controller.
  await page.evaluate(async rows => {
    const { createBanners } = await import('/banners.js');
    const old = document.querySelector('#portal-banners');
    const root = old.cloneNode(false);
    old.replaceWith(root);
    window.actions = [];
    const clock = { now: Date.now, uncertaintyMs: () => 0 };
    const ui = createBanners(root, (action, b) => {
      window.actions.push([action, b.id, b.revision]);
      if (action === 'dismiss') ui.show([{ ...rows[1], expiresAt: new Date(Date.now() + 300).toISOString() }], clock);
    });
    ui.show(rows, clock);
  }, [announcement, incident()]);
  const lines = page.locator('#portal-banners .bulletin');
  assert.deepEqual(await lines.evaluateAll(nodes => nodes.map(n => n.dataset.key)), ['incident', 'announcement']);
  await shot(page, 'joint');
  await page.locator('[data-bulletin=detail]').press('Enter');
  await page.locator('[data-bulletin=dismiss]').press('Enter');
  assert.deepEqual(await page.evaluate(() => window.actions), [['detail', 'notice', 3], ['dismiss', 'notice', 3]]);
  assert.equal(await page.locator('#portal-banners a').count(), 1);
  await lines.waitFor({ state: 'detached' });
});

test('switching tabs keeps an unexpired banner until fresh state arrives', async t => {
  const { page, state } = await open(t, false);
  const line = page.locator('#portal-banners a');
  await line.waitFor();
  const seen = Promise.withResolvers(), resume = Promise.withResolvers();
  await page.route('**/api/state', async route => {
    seen.resolve();
    await resume.promise;
    await route.fallback();
  }, { times: 1 });
  state.banners = [];
  await page.evaluate(() => {
    for (const hidden of [true, false]) {
      Object.defineProperty(document, 'hidden', { configurable: true, value: hidden });
      document.dispatchEvent(new Event('visibilitychange'));
    }
  });
  await seen.promise;
  try {
    assert.equal(await line.count(), 1);
  } finally {
    resume.resolve();
  }
  await line.waitFor({ state: 'detached' });
});

test('returning from sleep immediately removes expired text without waiting for the network', async t => {
  const { page } = await open(t, false);
  await page.waitForSelector('#portal-banners a');
  assert.equal(await page.evaluate(() => {
    const now = performance.now();
    performance.now = () => now + 4 * 60000;
    document.dispatchEvent(new Event('visibilitychange'));
    return document.querySelectorAll('#portal-banners a').length;
  }), 0);
});

test('changing the login clears the old banner before the next user loads', async t => {
  const { page, state } = await open(t, false);
  const line = page.locator('#portal-banners a');
  await line.waitFor();
  state.loginInstance = 'different';
  const seen = Promise.withResolvers(), resume = Promise.withResolvers();
  let reads = 0;
  await page.route('**/api/state', async route => {
    if (++reads === 2) {
      seen.resolve();
      await resume.promise;
    }
    await route.fallback();
  });
  await page.click('#btn-portal-refresh');
  await seen.promise;
  try {
    assert.equal(await line.count(), 0);
  } finally {
    state.banners = [];
    resume.resolve();
  }
  await page.locator('.figure').first().waitFor();
  assert.equal(await line.count(), 0);
});
