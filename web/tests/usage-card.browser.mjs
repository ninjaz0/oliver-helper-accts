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

async function portal(t, { role = 'tenant', time = defaultTime, ...options } = {}) {
  const page = await browser.newPage({ offline: true, serviceWorkers: 'block', reducedMotion: 'reduce',
    viewport: { width: 1280, height: 900 }, ...options });
  page.setDefaultTimeout(6000);
  const errors = [], reads = [];
  page.on('pageerror', e => errors.push(e.message));
  t.after(async () => { await page.close(); assert.deepEqual(errors, []); });
  const mock = { values: [11, 17, 22, 35, 20, 15].map(n => n * 1e6), invite: { code, shareCode: code }, reads };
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
    if (url.origin !== site || request.method() !== 'GET') {
      errors.push(request.method() + ' ' + path);
      return route.abort();
    }
    reads.push(path);
    if (path === '/') {
      return route.fulfill({ path: fileURLToPath(new URL('../index.html', import.meta.url)),
        headers: { 'Content-Security-Policy': "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; base-uri 'none'" } });
    }
    if (/^\/[a-z-]+\.(js|css|svg)$/.test(path)) {
      return route.fulfill({ path: fileURLToPath(new URL('..' + path, import.meta.url)) });
    }
    let json = { items: [], orders: [] };
    if (path === '/api/state') json = { serverTime: time, role, tenantId: 'demo', loginInstance: 'fake',
      tenants: [{ id: 'demo', name: '示例', userKind: 'exclusive' }], accounts: [], grants: [], devices: [], pools: [], exclusiveAccounts: [] };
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
  await page.locator('[data-home-go=usage]').first().click();
  assert.ok(!reads.some(p => p.startsWith('/usage-')));
  const click = selector => page.locator(selector).click();
  const ready = async () => {
    await page.waitForSelector('[data-save]:enabled');
    const size = await page.locator('.usage-card img').evaluate(async image => {
      await image.decode();
      return [image.naturalWidth, image.naturalHeight];
    });
    assert.deepEqual(size, [1080, 1440]);
  };
  const open = async () => { await click('#pu-card'); await ready(); };
  const screenshot = name => shots && page.screenshot({ path: join(shots, name + '.png') });
  return { page, mock, click, ready, open, screenshot };
}

async function exportCard(page, name) {
  const [download] = await Promise.all([page.waitForEvent('download'), page.click('[data-save]')]);
  if (shots) await download.saveAs(join(shots, name + '.png'));
  const bytes = await readFile(await download.path());
  assert.equal(bytes.readUInt32BE(16), 1080);
  assert.equal(bytes.readUInt32BE(20), 1440);
  // Long-press preview and download must share the exact same PNG.
  const matches = await page.locator('.usage-card img').evaluate((img, data) =>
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
  const image = page.locator('.usage-card img');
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
  assert.equal(await page.locator('.usage-card img').count(), 0);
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
  assert.match(await page.locator('.usage-card img').getAttribute('alt'), /^2026\.12\.28 – 2027\.01\.02，/);
  await exportCard(page, 'newyear');
});

test('changing the card and closing the dialog discard image data, including the exit animation', async t => {
  const { page, click, ready, open } = await portal(t, { reducedMotion: 'no-preference' });
  await open();
  for (const button of ['[data-change]', '[data-period=month]', '.usage-card input', '#pm-close']) {
    const old = await page.locator('.usage-card img').elementHandle();
    await click(button);
    assert.ok(await old.evaluate(el => !el.isConnected && !el.hasAttribute('src') && !el.hasAttribute('alt')));
    await old.dispose();
    if (button !== '#pm-close') await ready();
  }
  assert.equal(await page.locator('.usage-card img').count(), 0);
});
