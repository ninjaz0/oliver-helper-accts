// Run with playwright-core on NODE_PATH. All requests are intercepted offline.
// Optional USAGE_CARD_SHOTS points to an existing folder for visual checks.
import { before, after, test } from 'node:test';
import assert from 'node:assert/strict';
import { createRequire } from 'node:module';
import { readFile } from 'node:fs/promises';
import { join } from 'node:path';
import { fileURLToPath } from 'node:url';

const shots = process.env.USAGE_CARD_SHOTS;
const code = 'K7M9W2XB4R';
const site = 'https://example.invalid';
const defaultTime = '2026-12-26T21:10:00+08:00';
const totals = n => ({ observedTotal: n, input: n * .9, cachedInput: n * .6, output: n * .1, reasoningOutput: n * .03, eventCount: Math.ceil(n * .00003) });
function report(values, by, time) {
  const last = Date.parse(time.slice(0, 10));
  const formal = totals(values.reduce((a, b) => a + b, 0));
  return { available: true, enabled: true, by, summary: { formal },
    daily: values.map((n, i) => ({ bucket: new Date(last - (values.length - i - 1) * 86400000).toISOString().slice(0, 10), formal: totals(n) })),
    breakdown: [{ label: '示例', key: 'private', formal }] };
}

let browser;
before(async () => {
  const engine = process.env.ENGINE || 'chromium';
  browser = await createRequire(import.meta.url)('playwright-core')[engine].launch({
    executablePath: process.env.PW_EXECUTABLE,
    args: engine === 'chromium' ? ['--disable-background-networking', '--use-mock-keychain', '--password-store=basic'] : [],
  });
});
after(() => browser?.close());

async function portal(t, { role = 'tenant', time = defaultTime, album, ...options } = {}) {
  const page = await browser.newPage({ offline: true, serviceWorkers: 'block', reducedMotion: 'reduce',
    viewport: { width: 1280, height: 900 }, ...options });
  page.setDefaultTimeout(6000);
  const errors = [], reads = [];
  page.on('pageerror', e => errors.push(e.message));
  t.after(async () => { await page.close(); assert.deepEqual(errors, []); });
  const mock = { album, values: [11, 17, 22, 35, 20, 15].map(n => n * 1e6), invite: { code, shareCode: code }, reads };
  await page.addInitScript(() => {
    Math.random = () => 0;
    const paint = CanvasRenderingContext2D.prototype.fillText;
    window.labels = [];
    CanvasRenderingContext2D.prototype.fillText = function (value, ...args) {
      if (this.canvas.width === 1080 && this.canvas.height === 1440) window.labels.push(value);
      return paint.call(this, value, ...args);
    };
    // Never touch the user's clipboard.
    Object.defineProperty(navigator, 'clipboard', { configurable: true, value: {
      async write([item]) { window.copied = await item.getType('image/png'); },
    } });
  });
  await page.route('**/*', async route => {
    const request = route.request(), url = new URL(request.url()), path = url.pathname;
    if (url.origin === site && mock.album) {
      if (path === '/api/badges/claim' && request.method() === 'POST') {
        mock.album.pending = false;
        return route.fulfill({ json: { ids: ['summit'] } });
      }
      if (path === '/api/badges/notifications' && request.method() === 'PUT') {
        mock.album.notify = request.postDataJSON().notify;
        return route.fulfill({ json: {} });
      }
    }
    if (url.origin !== site || request.method() !== 'GET') {
      errors.push(request.method() + ' ' + path);
      return route.abort();
    }
    reads.push(path);
    if (path === '/') {
      return route.fulfill({ path: fileURLToPath(new URL('../index.html', import.meta.url)),
        headers: { 'Content-Security-Policy': "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; base-uri 'none'" } });
    }
    if (/^\/(medals\/)?[a-z-]+\.(js|css|svg)$/.test(path)) {
      return route.fulfill({ path: fileURLToPath(new URL('..' + path, import.meta.url)) });
    }
    let json = { items: [], orders: [] };
    if (path === '/api/state') json = { serverTime: time, role, tenantId: 'demo', loginInstance: 'fake',
      tenants: [{ id: 'demo', name: '示例', userKind: 'exclusive' }], accounts: [], grants: [], devices: [], pools: [], exclusiveAccounts: [] };
    if (path === '/api/badges') {
      if (mock.waitForBadges) await mock.waitForBadges;
      if (mock.badgeError) return route.fulfill({ status: 503, json: {} });
      json = mock.album || { enabled: false };
    }
    if (path === '/api/shop') json = { wallet: { cash: 0, bonus: 0 }, products: [] };
    if (path === '/api/invite') {
      if (!mock.invite) return route.abort();
      json = mock.invite;
    }
    if (path === '/api/usage/report') {
      const q = url.searchParams;
      if (q.get('includeEstimated') === '0') {
        if (mock.fail) return route.fulfill({ status: 503, json: { error: 'unavailable' } });
        if (mock.block) await mock.block;
        if (q.get('tz') !== 'Asia/Shanghai' || q.has('tenantId') || q.get('view') !== 'customer') errors.push('unexpected scope');
        mock.from = Number(q.get('from'));
      }
      json = report(mock.values, q.get('by') || 'model', time);
    }
    return route.fulfill({ json });
  });
  await page.goto(site);
  assert.ok(!reads.some(p => /badge|medals/.test(p)), 'no badge requests on home');
  await page.locator('[data-home-go=usage]').first().click();
  assert.ok(!reads.some(p => p.startsWith('/usage-')));
  const click = selector => page.locator(selector).click();
  const ready = async () => {
    await page.waitForSelector('[data-save]:enabled');
    const size = await page.locator('.usage-card__preview img').evaluate(async image => {
      await image.decode();
      return [image.naturalWidth, image.naturalHeight];
    });
    assert.deepEqual(size, [1080, 1440]);
  };
  const open = async () => { await click('#pu-card'); await ready(); };
  const screenshot = name => shots && page.screenshot({ path: join(shots, name + '.png') });
  return { page, mock, click, ready, open, screenshot };
}

async function exportCard(page, name, pin = false) {
  // WebKit transfers the full PNG to the download process. Give that event
  // its own timeout without extending the deadline for the button to work.
  const [download] = await Promise.all([page.waitForEvent('download', { timeout: 20000 }),
    page.click(pin ? '[data-save-pin]' : '[data-save]')]);
  if (shots && name) await download.saveAs(join(shots, name + '.png'));
  const bytes = await readFile(await download.path());
  assert.equal(bytes.readUInt32BE(16), 1080);
  assert.equal(bytes.readUInt32BE(20), 1440);
  // Long-press preview and download must share the exact same PNG.
  const matches = await page.locator(pin ? '.medal-preview img' : '.usage-card__preview img').evaluate((img, data) =>
    img.currentSrc === 'data:image/png;base64,' + data, bytes.toString('base64'));
  assert.ok(matches);
  return bytes;
}

test('actual portal, all styles, one frame for preview, download and copy', async t => {
  const { page, mock, click, ready, open, screenshot } = await portal(t);
  await screenshot('entrylight');
  await page.locator('#pu-card').focus();
  await page.keyboard.press('Enter');
  await ready();
  assert.equal(mock.from, Date.parse('2026-12-21T00:00:00+08:00'));
  await screenshot('dialoglight');
  const image = page.locator('.usage-card__preview img');
  const label = () => image.getAttribute('alt');
  assert.equal(await label(), '2026.12.21 – 12.26，1.2 亿 Token，最忙的一天 12 月 24 日，最长连续使用 6 天，邀请码 ' + code);
  const painted = () => page.evaluate(() => window.labels.splice(0));
  const allowed = ['Codex 战报', '2026.12.21 – 12.26', '1.2', '亿 Token', '最忙的一天', '12 月 24 日',
    '最长连续使用', '6 天', 'Oliver ACCTS', '邀请码', code];
  assert.deepEqual((await painted()).sort(), allowed.sort());
  const first = await exportCard(page, 'card1');
  await click('[data-copy-card]');
  await page.waitForFunction(() => window.copied);
  assert.ok(await page.evaluate(async data => {
    const copied = new Uint8Array(await window.copied.arrayBuffer()), raw = atob(data);
    return copied.length === raw.length && copied.every((n, i) => n === raw.charCodeAt(i));
  }, first.toString('base64')));
  await click('[data-period=month]');
  await ready();
  assert.equal(mock.from, Date.parse('2026-12-01T00:00:00+08:00'));
  assert.ok(first.equals(await exportCard(page, 'month')));
  await click('[data-period=week]');
  await ready();
  for (const n of [2, 3]) {
    await click('[data-change]');
    await ready();
    assert.ok(!first.equals(await exportCard(page, 'card' + n)));
  }
  assert.ok((await painted()).every(label => allowed.includes(label)));
  await click('.usage-card input');
  await ready();
  assert.ok(!(await label()).includes(code));
  assert.ok(!(await painted()).includes(code));
  await exportCard(page, 'withoutcode');
  await click('[data-period=month]');
  await ready();
  assert.ok(!await page.isChecked('.usage-card input'));
  assert.ok(!(await label()).includes(code));
  await page.keyboard.press('Escape');
  assert.equal(await image.count(), 0);
  mock.values = [8642];
  mock.invite = { code };
  await open();
  assert.ok(!await page.locator('.usage-card input').isVisible());
  assert.equal(await label(), '2026.12.26，8,642 Token，本周已记录 1 天');
  for (const n of [1, 2, 3]) {
    if (n > 1) { await click('[data-change]'); await ready(); }
    assert.equal(await label(), '2026.12.26，8,642 Token，本周已记录 1 天');
    await exportCard(page, 'new' + n);
  }
});

test('no stale exports during loading, empty or failed reads, retry and session change', async t => {
  const { page, mock, click, ready, open } = await portal(t);
  await open();
  const gate = Promise.withResolvers();
  mock.block = gate.promise;
  await click('[data-period=month]');
  assert.ok(await page.isDisabled('[data-save]'));
  assert.equal(await page.locator('.usage-card__preview img').count(), 0);
  mock.block = null;
  mock.values = [];
  await click('[data-period=week]');
  await page.getByText('本周还没有用量').waitFor();
  gate.resolve();
  mock.fail = true;
  await click('[data-period=month]');
  await page.getByText('重试', { exact: true }).last().waitFor();
  assert.ok(await page.isDisabled('[data-copy-card]'));
  mock.fail = false;
  mock.values = [100000];
  mock.invite = null;
  await click('.usage-card__preview button');
  await ready();
  assert.ok(!await page.locator('.usage-card input').isVisible());
  await page.evaluate(() => { navigator.clipboard.write = () => Promise.reject(new Error()); });
  await click('[data-copy-card]');
  await page.getByText('复制失败，请保存 PNG').waitFor();
  await page.evaluate(() => new BroadcastChannel('accts-session-change').postMessage('changed'));
  await page.waitForSelector('.usage-card', { state: 'detached' });
});

for (const [name, width, height, colorScheme] of [
  ['dark', 1280, 900, 'dark'], ['lightmobile', 390, 844, 'light'], ['darkmobile', 360, 780, 'dark'],
]) test('layout ' + name, async t => {
  const { page, open, screenshot } = await portal(t, { viewport: { width, height }, colorScheme, deviceScaleFactor: width < 500 ? 2 : 1 });
  await screenshot('entry' + name);
  await open();
  await screenshot('dialog' + name);
  assert.deepEqual(await page.locator('#portal-modal,#pm-body,#pm-foot').evaluateAll(nodes =>
    nodes.map(n => [n.scrollWidth - n.clientWidth, n.scrollHeight - n.clientHeight])), [[0, 0], [0, 0], [0, 0]]);
});

test('administrator preview has no share entry and does not read invitations', async t => {
  const { page, mock } = await portal(t, { role: 'platform' });
  assert.equal(await page.locator('#pu-card').isVisible(), false);
  assert.ok(!mock.reads.includes('/api/invite'));
});

test('New Year dates leave room for the title in all three styles with a wide fallback font', async t => {
  const { page, click, ready, open } = await portal(t, { time: '2027-01-02T21:10:00+08:00' });
  await page.evaluate(() => {
    const proto = CanvasRenderingContext2D.prototype;
    const font = Object.getOwnPropertyDescriptor(proto, 'font');
    const paint = proto.fillText;
    // Exercise the same rendering code with a wide system face.
    Object.defineProperty(proto, 'font', { ...font, set(value) {
      font.set.call(this, value.replace(/px .+$/, 'px monospace'));
    } });
    window.header = [];
    proto.fillText = function (value, x, y, maxWidth) {
      if (this.canvas.width === 1080 && y < 160) {
        const width = this.measureText(value).width;
        window.header.push({ value, x, width, maxWidth });
      }
      return paint.apply(this, arguments);
    };
  });
  await open();
  for (const style of ['mountain', 'poster', 'arcade']) {
    if (style !== 'mountain') { await click('[data-change]'); await ready(); }
    const [title, date] = await page.evaluate(() => window.header.splice(0));
    assert.equal(title.value, 'Codex 战报');
    assert.equal(date.value, '2026.12.28 – 2027.01.02');
    const gap = date.x - Math.min(date.width, date.maxWidth) - title.x - title.width;
    assert.ok(gap >= 24, style + ' title/date gap: ' + gap);
    assert.ok(date.width <= date.maxWidth + 1, style + ' date is squeezed');
  }
});

test('New Year poster uses the actual cross-year week in the exported PNG', async t => {
  const { page, click, ready, open } = await portal(t, { time: '2027-01-02T21:10:00+08:00' });
  await open();
  await click('[data-change]');
  await ready();
  assert.match(await page.locator('.usage-card__preview img').getAttribute('alt'), /^2026\.12\.28 – 2027\.01\.02，/);
  await exportCard(page, 'newyear');
});

test('changing the card and closing the dialog discard image data, including the exit animation', async t => {
  const { page, click, ready, open } = await portal(t, { reducedMotion: 'no-preference' });
  await open();
  for (const button of ['[data-change]', '[data-period=month]', '.usage-card input', '#pm-close']) {
    const old = await page.locator('.usage-card__preview img').elementHandle();
    await click(button);
    assert.ok(await old.evaluate(el => !el.isConnected && !el.hasAttribute('src') && !el.hasAttribute('alt')));
    await old.dispose();
    if (button !== '#pm-close') await ready();
  }
  assert.equal(await page.locator('.usage-card__preview img').count(), 0);
});

function sampleAlbum() {
  return { enabled: true, ready: true, pending: true, notify: true, renewable: true,
    remaining: 10, days: 18, streak: 6, tokens: 140000000,
    awards: ['sail', 'sprout', 'balloons', 'flight', 'moon', 'camp', 'summit'].map((id, i) =>
      ({ id, date: ['','2026-12-08','2026-12-10','2026-12-14','2026-12-16','2026-12-12','2026-12-24'][i] })) };
}

async function artwork(page, selector) {
  await page.locator(selector).first().waitFor();
  await page.locator(selector).evaluateAll(imgs => Promise.all(imgs.map(i => i.decode())));
}

for (const [name, width, colorScheme] of [['light', 1250, 'light'], ['dark', 1250, 'dark'], ['mobile', 390, 'light']]) {
  test('badges: album and share ' + name, async t => {
    const { page, click, mock, screenshot, open } = await portal(t, { album: sampleAlbum(),
      viewport: { width, height: width < 500 ? 844 : 990 }, colorScheme });
    await page.waitForSelector('.medal-toast');
    await screenshot('notice' + name);
    assert.ok(!mock.reads.some(p => p.startsWith('/medals/')));
    await click('.medal-toast .link-btn');
    const shelf = '#badge-shelf .medal';
    await artwork(page, shelf + ' img');
    assert.equal(await page.locator(shelf).count(), 12);
    assert.equal(await page.locator('#badge-shelf button').count(), 7);
    assert.match(await page.locator('[data-medal=planet]').textContent(), /还差 8.6 亿/);
    if (shots) await page.screenshot({ path: join(shots, 'album' + name + '.png'), fullPage: true });
    await click('#badge-notify');
    await page.waitForSelector('#badge-notify:enabled');
    assert.equal(mock.album.notify, false);
    await click('[data-medal=moon]');
    await artwork(page, '.medal-preview img');
    await screenshot('moon' + name);
    const img = page.locator('.medal-preview img');
    assert.deepEqual(await img.evaluate(i => [i.naturalWidth, i.naturalHeight]), [1080, 1440]);
    await exportCard(page, name === 'light' ? 'moon' : '', true);
    await click('[data-copy-pin]');
    await page.waitForFunction(() => window.copied);
    await page.keyboard.press('Escape');
    await click('#portal-badges .page__back');
    await open();
    await artwork(page, '.medal-picker img');
    const selected = page.locator('.medal-picker input:checked');
    assert.equal(await selected.count(), 0);
    const choose = pin => page.locator('.medal-picker label').filter({ hasText: pin }).click();
    for (const pin of ['亿点高度', '月亮值班', '周末野营']) await choose(pin);
    assert.equal(await selected.count(), 3);
    assert.equal(await page.locator('.medal-picker input:disabled').count(), 4);
    const report = page.locator('.usage-card__preview img');
    assert.match(await report.getAttribute('alt'), /亿点高度，月亮值班，周末野营/);
    await artwork(page, '.usage-card__preview img');
    await screenshot('pick' + name);
    if (name === 'light') {
      await exportCard(page, 'report');
      await click('[data-period=month]');
      await page.waitForSelector('[data-save]:enabled');
      assert.equal(await selected.count(), 3);
      await choose('月亮值班');
      await choose('七日航线');
      await click('[data-change]');
      assert.match(await report.getAttribute('alt'), /亿点高度，周末野营，七日航线/);
    }
    await page.keyboard.press('Escape');
    await open();
    assert.equal(await selected.count(), 0);
  });
}

test('badges: named row in every style with one to three pins and a single day', async t => {
  const album = { ...sampleAlbum(), pending: false };
  const { page, mock, open, click, ready } = await portal(t, { album });
  const names = ['亿点高度', '月亮值班', '周末野营'];
  const choose = name => page.locator('.medal-picker label').filter({ hasText: name }).click();
  const painted = () => page.evaluate(() => window.labels.splice(0));
  const src = () => page.locator('.usage-card__preview img').getAttribute('src');
  const phone = shots && await browser.newPage({ offline: true, viewport: { width: 390, height: 520 } });
  if (phone) t.after(() => phone.close());
  async function check(name, count) {
    await ready();
    const labels = await painted();
    assert.deepEqual(labels.filter(x => names.includes(x)), names.slice(0, count));
    assert.ok(labels.indexOf(names[0]) < labels.indexOf('Oliver ACCTS'));
    if (name.includes('single')) assert.ok(labels.includes('本周已记录 1 天'));
    if (!shots) return;
    const png = await exportCard(page, name);
    await phone.setContent('<body style="margin:0"><img width="390" height="520"></body>');
    await phone.locator('img').evaluate(async (el, data) => {
      el.src = 'data:image/png;base64,' + data;
      await el.decode();
    }, png.toString('base64'));
    await phone.screenshot({ path: join(shots, name + '-390.png') });
  }
  await open();
  await artwork(page, '.medal-picker img');
  for (const style of ['mountain', 'poster', 'arcade']) {
    const original = await src();
    for (const [i, name] of names.entries()) {
      await painted();
      await choose(name);
      await check(style + '-' + (i + 1), i + 1);
    }
    for (const name of names) await choose(name);
    assert.ok(await src() === original, 'deselecting all must restore the original PNG');
    await click('[data-change]');
    await ready();
  }
  await page.keyboard.press('Escape');
  mock.values = [8642];
  await open();
  await artwork(page, '.medal-picker img');
  for (const name of names.slice(0, 2)) await choose(name);
  await painted();
  await choose(names[2]);
  for (const style of ['mountain', 'poster', 'arcade']) {
    await check(style + '-single', 3);
    await click('.usage-card__settings input');
    await check(style + '-single-noinvite', 3);
    await click('.usage-card__settings input');
    await painted();
    await click('[data-change]');
  }
});

test('badges: refreshing usage keeps the entry visible until the new response', async t => {
  const { page, mock, click } = await portal(t, { album: { ...sampleAlbum(), pending: false } });
  await page.waitForSelector('#pu-badges');
  const gate = Promise.withResolvers();
  mock.waitForBadges = gate.promise;
  try {
    await Promise.all([page.waitForRequest(site + '/api/badges'), click('#btn-portal-refresh')]);
    assert.ok(await page.isVisible('#pu-badges'));
    mock.album.enabled = false;
  } finally {
    gate.resolve();
  }
  await page.waitForSelector('#pu-badges', { state: 'hidden' });
});

test('badges: the report is usable before badges arrive', async t => {
  const { page, open, mock } = await portal(t, { album: { ...sampleAlbum(), pending: false } });
  await page.waitForSelector('#pu-badges');
  const gate = Promise.withResolvers();
  mock.waitForBadges = gate.promise;
  try {
    await open();
    assert.equal(await page.locator('.medal-picker').count(), 0);
    assert.ok(await page.isEnabled('[data-save]'));
  } finally {
    gate.resolve();
  }
  await artwork(page, '.medal-picker img');
  assert.equal(await page.locator('.medal-picker input:checked').count(), 0);
});

test('badges: backfill, full collection and 100-day poster', async t => {
  const album = { ...sampleAlbum(), pending: false, ready: false, renewable: false,
    days: 100, tokens: 1e9, remaining: 0 };
  for (const id of ['dawn', 'book', 'pine', 'planet', 'rabbit']) album.awards.push({ id, date: '2026-12-26' });
  const { page, click, screenshot } = await portal(t, { album });
  await click('#pu-badges');
  await page.waitForSelector('#badge-shelf[aria-busy=true] .medal-placeholder');
  await screenshot('loading');
  album.ready = true;
  await artwork(page, '#badge-shelf img');
  assert.equal(await page.locator('#badge-count').textContent(), '12 / 12');
  assert.equal(await page.locator('#badge-shelf button').count(), 12);
  if (shots) await page.screenshot({ path: join(shots, 'collection.png'), fullPage: true });
  await click('[data-medal=pine]');
  await artwork(page, '.medal-preview img');
  await exportCard(page, 'pine', true);
});

test('badges: failed read, empty and changing user', async t => {
  const album = { ...sampleAlbum(), pending: false, awards: [], days: 0, tokens: 0, streak: 0, remaining: 28, renewable: false };
  const { page, mock, click, screenshot } = await portal(t, { album });
  await page.waitForSelector('#pu-badges');
  mock.badgeError = true;
  await click('#pu-badges');
  await page.waitForSelector('#badge-shelf [role=alert]');
  await screenshot('error');
  mock.badgeError = false;
  await click('#badge-shelf button');
  await artwork(page, '#badge-shelf img');
  assert.equal(await page.locator('#badge-count').textContent(), '0 / 11');
  assert.equal(await page.locator('[data-medal=book]').count(), 0);
  await screenshot('empty');
  await page.evaluate(() => new BroadcastChannel('accts-session-change').postMessage('changed'));
  await page.waitForSelector('#badge-shelf img', { state: 'detached' });
});

test('badges: only the three rollout modes in the admin console', async t => {
  const page = await browser.newPage({ offline: true, serviceWorkers: 'block', reducedMotion: 'reduce',
    viewport: { width: 1250, height: 790 } });
  page.setDefaultTimeout(6000);
  let mode = 'off';
  const errors = [];
  page.on('pageerror', err => errors.push(err.message));
  t.after(async () => { await page.close(); assert.deepEqual(errors, []); });
  await page.route('**/*', route => {
    const req = route.request(), url = new URL(req.url()), path = url.pathname;
    if (url.origin !== site) return route.abort();
    if (path === '/admin/' || /^\/(admin\/)?[a-z-]+\.(js|css|svg)$/.test(path)) {
      const file = path === '/admin/' ? '/admin/index.html' : path;
      return route.fulfill({ path: fileURLToPath(new URL('..' + file, import.meta.url)) });
    }
    if (path === '/api/state') return route.fulfill({ json: { role: 'platform', serverTime: defaultTime, loginInstance: 'fake',
      summary: {}, tenants: [], accounts: [], devices: [], grants: [], exclusiveAccounts: [], pools: [], swapRequests: [] } });
    if (path === '/api/admin/badges') {
      if (req.method() === 'PUT') mode = req.postDataJSON().mode;
      return route.fulfill({ json: { mode } });
    }
    return route.fulfill({ json: { items: [] } });
  });
  await page.goto(site + '/admin/');
  await page.click('[data-tab=tenants]');
  await page.click('#btn-badge-mode');
  await page.waitForSelector('#badge-mode-save');
  const modes = page.locator('[name=badge-mode]');
  assert.equal(await modes.count(), 3);
  assert.equal(await modes.first().isChecked(), true);
  await modes.nth(1).check();
  if (shots) await page.screenshot({ path: join(shots, 'admin.png') });
  await page.click('#badge-mode-save');
  await page.waitForSelector('#badge-mode-save', { state: 'detached' });
  assert.equal(mode, 'test');
});
