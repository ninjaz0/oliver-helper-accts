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
    tenants: [{ id: 't', name: '林', username: 'lin', status: 'active', userKind: 'exclusive', maxDevices: 3 }],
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

function notices() {
  return ['今晚 23:00 维护，预计持续 10 分钟', '新版客户端开放内测', '周末客服时间调整'].map((title, i) => ({
    id: 'ann' + i, title, body: i ? '' : '维护期间暂时无法切换账号。\n已在使用的账号不受影响。',
    link: i ? '' : 'https://example.com/news', revision: 1, level: i ? 'normal' : 'important',
    startsAt: later([-2, 4, -48][i]), expiresAt: later([6, 28, -24][i]),
    audience: i === 1 ? 'insiders' : 'all', reads: [32, 0, 85][i],
  }));
}

test('announcement admin previews, schedules, edits and withdraws alongside OpenAI status', async t => {
  const { page, data, posts } = await open(t, true);
  await page.setViewportSize({ width: 1280, height: 980 });
  const items = notices();
  Object.assign(data, { official: incident(), audience: 'all' });
  await page.route('**/api/admin/announcements**', route => {
    if (route.request().method() === 'GET') return route.fulfill({ json: { items, more: false, serverTime: later(0) } });
    const change = route.request().postDataJSON();
    posts.push(change);
    if (change.action === 'create') items.splice(1, 0, { ...change, id: 'new', revision: 1, reads: 0 });
    else Object.assign(items[0], change, { revision: change.revision + 1, withdrawnAt: change.action === 'withdraw' ? later(0) : undefined });
    return route.fulfill({ json: { ok: true } });
  });
  await page.click('#sidebar-nav [data-tab=devices]');
  await page.click('#sub-nav [data-tab=announcements]');
  await page.waitForSelector('[data-incident=hide]');
  await page.waitForSelector('.ann-title');
  await shot(page, 'admin-list');
  const save = async () => {
    await page.locator('#ann-save').press('Enter');
    await page.waitForSelector('#ann-save', { state: 'detached' });
  };
  await page.click('#btn-primary-cta');
  await page.fill('[name=headline]', '<em>测试</em>');
  await page.fill('[name=link]', 'http://example.com');
  assert.equal(await page.locator('#ann-save').isDisabled(), true);
  assert.equal(await page.locator('#ann-preview em, #ann-preview a').count(), 0);
  await page.fill('[name=headline]', '新版客户端邀请你试用');
  await page.fill('textarea[name=body]', '更新后可以在账号页查看近期公告。\n欢迎告诉我们使用感受。');
  await page.fill('[name=link]', 'https://example.com/beta');
  await page.locator('#ann-form label').filter({ hasText: /^重要$/ }).click();
  await page.locator('#ann-form label').filter({ hasText: /^定时$/ }).click();
  await page.selectOption('#ann-form select', 'selected');
  await page.click('#ann-save');
  await page.waitForSelector('#ann-error:not([hidden])');
  await page.check('[name=recipients]');
  await page.waitForSelector('#ann-error[hidden]', { state: 'attached' });
  assert.ok(await page.locator('#ann-form .segmented__item').evaluateAll(labels =>
    labels.length === 4 && labels.every(el => getComputedStyle(el).justifyContent === 'center')));
  const times = await page.locator('#ann-form input[type=datetime-local]').evaluateAll(fields => fields.map(el => el.name));
  assert.deepEqual(times, ['start', 'end']);
  assert.equal(await page.locator('#ann-form .field__label').filter({ hasText: '北京时间' }).count(), 2);
  await shot(page, 'admin-compose');
  await save();
  assert.deepEqual(posts[0].recipients, ['t']);
  assert.equal(posts[0].level, 'important');
  assert.ok(Date.parse(posts[0].startsAt) > Date.now());
  assert.ok(posts[0].requestId.length >= 16);
  await page.waitForSelector('[data-key=new]');
  await page.click('[data-key=ann0] [data-ann=edit]');
  assert.equal(await page.locator('#ann-form select').count(), 0);
  await page.fill('[name=headline]', '今晚 23:00 维护，预计持续 15 分钟');
  await save();
  assert.equal(posts[1].action, 'edit');
  assert.equal(posts[1].revision, 1);
  await page.getByText(/持续 15 分钟/).first().waitFor();
  await page.click('[data-key=ann0] [data-ann=withdraw]');
  await save();
  assert.deepEqual(posts[2], { action: 'withdraw', id: 'ann0', revision: 2 });
  await page.waitForSelector('[data-key=ann0] [data-ann=view]');
  await page.setViewportSize({ width: 390, height: 844 });
  await page.click('#btn-primary-cta');
  await page.fill('[name=headline]', '新版客户端邀请你试用');
  await shot(page, 'admin-mobile');
});

test('announcement portal opens history, marks details read once and preserves the incident', async t => {
  const { page, state, posts } = await open(t, false);
  const items = notices();
  items[1].startsAt = later(-3);
  items[2].read = true;
  function update() {
    const left = items.filter(x => !x.read);
    const a = left[0];
    state.hasAnnouncements = items.length > 0;
    state.announcementsVersion = items.map(a => a.id + ':' + a.revision).join(',');
    state.moreAnnouncements = Math.max(0, left.length - 1);
    state.banners = [incident()];
    if (a) state.banners.push({ kind: 'announcement', id: a.id, revision: a.revision, text: a.title,
      action: 'detail', dismissible: true, level: a.level, expiresAt: a.expiresAt });
  }
  update();
  await page.route('**/api/announcements**', route => {
    const req = route.request(), id = new URL(req.url()).searchParams.get('id');
    if (id && !items.some(a => a.id === id)) return route.fulfill({ status: 404, json: { error: '公告已撤下' } });
    if (req.method() === 'GET') return route.fulfill({ json: { items: items.filter(a => !id || id === a.id), serverTime: later(0) } });
    posts.push(req.postDataJSON());
    items.find(a => a.id === posts.at(-1).id).read = true;
    update();
    return route.fulfill({ json: { ok: true } });
  });
  await page.waitForSelector('.figure');
  await page.click('#btn-portal-refresh');
  await page.waitForSelector('[data-bulletin=more]');
  await shot(page, 'portal-joint');
  await page.emulateMedia({ colorScheme: 'dark' });
  await shot(page, 'portal-dark');
  await page.setViewportSize({ width: 390, height: 844 });
  await shot(page, 'portal-mobile');
  await page.click('[data-bulletin=more]');
  await page.waitForSelector('.announcement-entry');
  assert.equal(posts.length, 0);
  await page.locator('.announcement-entry').first().click();
  await page.waitForSelector('.announcement-detail a');
  await page.waitForSelector('[data-bulletin=more]', { state: 'detached' });
  assert.equal(await page.locator('.announcement-detail a').textContent(), 'https://example.com/news ↗');
  await shot(page, 'portal-detail');
  await page.click('#pm-close');
  await page.click('[data-bulletin=dismiss]');
  await page.waitForSelector('[data-bulletin=detail]', { state: 'detached' });
  assert.deepEqual(posts, [{ id: 'ann0', revision: 1 }, { id: 'ann1', revision: 1 }]);
  assert.equal(await page.locator('#portal-banners a').count(), 1);
  await page.setViewportSize({ width: 1120, height: 760 });
  await page.emulateMedia({ colorScheme: 'light' });
  await page.click('#btn-account');
  await page.click('#menu-announcements');
  await page.waitForSelector('.announcement-entry');
  await shot(page, 'portal-history');
  await page.locator('.announcement-entry').first().click();
  await page.waitForSelector('.announcement-detail');
  items.shift();
  update();
  await page.evaluate(() => document.querySelector('#btn-portal-refresh').click());
  await page.waitForSelector('#portal-modal[open]', { state: 'detached' });
  assert.equal(await page.locator('.announcement-detail a').count(), 0);
  items.length = 0;
  update();
  await page.click('#btn-portal-refresh');
  await page.waitForSelector('#menu-announcements[hidden]', { state: 'attached' });
  assert.equal(posts.length, 2);
});

test('announcement defaults need only a title and reuse the same request after verification', async t => {
  const { page, posts } = await open(t, true);
  const items = [];
  await page.route('**/api/admin/announcements**', route => {
    if (route.request().method() === 'GET') return route.fulfill({ json: { items, more: false, serverTime: later(0) } });
    const change = route.request().postDataJSON();
    posts.push(change);
    if (posts.length === 1) return route.fulfill({ status: 403, json: { code: 'verify_required' } });
    items.push({ ...change, id: 'first', startsAt: later(0), revision: 1, reads: 0 });
    return route.fulfill({ json: { ok: true } });
  });
  await page.click('#sidebar-nav [data-tab=devices]');
  await page.click('#sub-nav [data-tab=announcements]');
  await page.getByText('还没有公告').waitFor();
  await page.click('#btn-primary-cta');
  await page.fill('[name=headline]', '今晚 23:00 维护');
  await page.locator('#ann-save').press('Enter');
  await page.fill('#verify-value', 'test');
  await page.locator('[form=verify-form]').press('Enter');
  await page.waitForSelector('[data-key=first]');
  assert.deepEqual(posts[0], posts[1]);
  assert.equal(posts[1].level, 'normal');
  assert.equal(posts[1].audience, 'all');
  assert.equal(posts[1].startsAt, undefined);
  assert.ok(Math.abs(Date.parse(posts[1].expiresAt) - Date.now() - 86400000) < 65000);
  await page.click('#sub-nav [data-tab=devices]');
  await page.click('#sub-nav [data-tab=announcements]');
  await page.click('[data-key=first] [data-ann=edit]');
  assert.equal(await page.inputValue('[name=headline]'), '今晚 23:00 维护');
});

for (const field of ['[type=search]', '[name=headline]', '[name=link]']) {
  test('announcement Enter never publishes from ' + field, async t => {
    const { page, posts } = await open(t, true);
    await page.route('**/api/admin/announcements**', route => {
      if (route.request().method() === 'POST') posts.push(route.request().postDataJSON());
      return route.fulfill({ json: { items: [], ok: true } });
    });
    await page.click('#sidebar-nav [data-tab=devices]');
    await page.click('#sub-nav [data-tab=announcements]');
    await page.click('#btn-primary-cta');
    const form = page.locator('#ann-form');
    await form.locator('[name=headline]').fill('测试');
    await form.locator('[name=link]').fill('https://example.com');
    await form.locator('select').selectOption('selected');
    await form.locator('[name=recipients]').check();
    await form.locator('[type=search]').fill('林');
    await form.evaluate(el => {
      window.implicitSubmits = 0;
      el.addEventListener('submit', () => window.implicitSubmits++);
    });
    await form.locator(field).press('Enter');
    assert.equal(await page.evaluate(() => window.implicitSubmits), 0);
    assert.equal(posts.length, 0);
    assert.equal(await form.locator('[name=recipients]').isChecked(), true);
    await form.locator('textarea').press('Enter');
    assert.equal(await form.locator('textarea').inputValue(), '\n');
    await form.locator('textarea').fill('时间\t待定');
    assert.equal(await form.locator('#ann-preview p').textContent(), '时间 待定');
    await page.click('#ann-save');
    await form.waitFor({ state: 'detached' });
    assert.equal(posts.length, 1);
    assert.equal(posts[0].body, '时间 待定');
  });
}

async function portalNotice(t) {
  const { page, state } = await open(t, false);
  const [a] = notices();
  await page.waitForSelector('.figure');
  state.hasAnnouncements = true;
  state.announcementsVersion = 'one';
  state.banners = [{ kind: 'announcement', action: 'detail', dismissible: true, ...a, text: a.title }];
  await page.route('**/api/announcements**', route => {
    if (route.request().method() === 'GET') return route.fulfill({ json: { items: [a] } });
    state.banners = [];
    return route.fulfill({ json: { ok: true } });
  });
  await page.click('#btn-portal-refresh');
  await page.waitForSelector('[data-bulletin=detail]');
  return { page, state };
}

test('announcement stays open on a failed refresh but closes after withdrawal', async t => {
  const { page, state } = await portalNotice(t);
  await page.route('**/api/state', route => route.fulfill({ status: 503, json: { error: '稍后重试' } }), { times: 1 });
  await page.click('[data-bulletin=detail]');
  await page.waitForSelector('[data-bulletin=detail]', { state: 'detached' });
  assert.equal(await page.locator('.announcement-detail').isVisible(), true);
  await page.evaluate(() => window.dispatchEvent(new Event('offline')));
  assert.equal(await page.locator('.announcement-detail').isVisible(), true);
  state.hasAnnouncements = false;
  await page.evaluate(() => document.querySelector('#btn-portal-refresh').click());
  await page.waitForSelector('.announcement-detail', { state: 'detached' });
});

test('announcement keyboard dismiss restores focus to the account menu when the last banner leaves', async t => {
  const { page } = await portalNotice(t);
  await page.locator('[data-bulletin=dismiss]').press('Enter');
  await page.waitForSelector('[data-bulletin=dismiss]', { state: 'detached' });
  assert.equal(await page.evaluate(() => document.activeElement.id), 'btn-account');
});
