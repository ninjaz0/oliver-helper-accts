// Run with playwright-core on NODE_PATH. All routes, including assets, stay local.
import { test, before, after } from 'node:test';
import assert from 'node:assert/strict';
import { createRequire } from 'node:module';
import { readFile } from 'node:fs/promises';

let browser;
before(async () => {
  const engine = createRequire(import.meta.url)('playwright-core')[process.env.ENGINE || 'chromium'];
  browser = await engine.launch({ executablePath: process.env.PW_EXECUTABLE });
});
after(() => browser?.close());

async function inbox(t, size = 4, { hidden, failReads = 0, legacy = false } = {}) {
  const page = await browser.newPage({ viewport: { width: 1440, height: 900 }, reducedMotion: 'reduce' });
  page.setDefaultTimeout(5000);
  if (hidden) await page.addInitScript(() => Object.defineProperty(document, 'hidden', { configurable: true, value: true }));
  const problems = [];
  page.on('pageerror', e => problems.push(e.message));
  t.after(async () => { await page.close(); assert.deepEqual(problems, []); });
  const reports = Array.from({ length: size }, (_, i) => ({
    id: 'R-' + i, kind: i % 2 ? 'manual' : 'error', title: '反馈 ' + i, status: 'new', version: 1,
    createdAt: 1000 - i, verified: true, tenantId: 'ten_test', deviceId: 'dev_test', adminNote: '',
  }));
  const errors = [], reads = [];
  await page.route('**/*', async route => {
    const req = route.request(), url = new URL(req.url()), path = url.pathname, q = url.searchParams;
    if (url.origin !== 'https://reports.test') return route.abort();
    if (path === '/admin/' || /^\/(admin\/)?[a-z-]+\.(js|css|svg)$/.test(path)) {
      const file = path === '/admin/' ? '/admin/index.html' : path;
      return route.fulfill({ body: await readFile(new URL('..' + file, import.meta.url)),
        contentType: file.endsWith('.js') ? 'text/javascript' : file.endsWith('.css') ? 'text/css' : file.endsWith('.svg') ? 'image/svg+xml' : 'text/html' });
    }
    let json = { items: [], orders: [], topups: [], total: 0, alerts: [], known: '' };
    if (path === '/api/state') json = { serverTime: new Date().toISOString(), role: 'platform', summary: {},
      tenants: [{ id: 'ten_test', name: '小周' }], devices: [{ id: 'dev_test', name: '书房电脑' }], accounts: [], exclusiveAccounts: [], grants: [], pools: [] };
    if (path === '/api/error-logs/summary') json = {
      newReports: reports.filter(r => r.status === 'new').length, openReports: reports.filter(r => r.status !== 'resolved').length,
      newServerErrors: errors.filter(e => !e.seen && !e.resolvedAt).length, openServerErrors: errors.filter(e => !e.resolvedAt).length,
    };
    if (path === '/api/reports') {
      const items = reports.filter(r => legacy || !q.get('ids') || q.get('ids').split(',').includes(r.id))
        .filter(r => ['kind', 'status'].every(k => !q.get(k) || r[k] === q.get(k)));
      if (!legacy && q.get('openFirst')) items.sort((a,b) => (a.status === 'resolved') - (b.status === 'resolved'));
      const offset = Number(q.get('offset'));
      json = { items: items.slice(offset, offset + Number(q.get('limit'))), total: items.length };
      if (!legacy && q.get('openFirst')) json.order = items.map(r => r.id);
    }
    if (path === '/api/server-errors') json = errors.slice().sort((a, b) => !!a.resolvedAt - !!b.resolvedAt);
    if (path === '/api/error-logs/seen') {
      const batch = req.postDataJSON();
      reads.push(batch);
      if (failReads-- > 0) return route.fulfill({ status: 503, json: { error: '稍后重试' } });
      json = { versions: {} };
      for (const { id, version } of batch.reports || []) {
        const r = reports.find(x => x.id === id);
        if (r?.status === 'new' && r.version === version) { r.status = 'triaged'; json.versions[id] = ++r.version; }
      }
      for (const e of batch.errors || []) errors.find(x => x.fingerprint === e.fingerprint && x.version === e.version).seen = true;
    }
    if (path.startsWith('/api/client-reports/')) {
      const r = reports.find(x => path.endsWith('/' + x.id));
      json = r;
      if (req.method() === 'PATCH') {
        const patch = req.postDataJSON();
        if (patch.expectedVersion !== r.version) return route.fulfill({ status: 409, json: { error: '版本变化' } });
        Object.assign(r, patch, { version: r.version + 1 });
        json = { ok: true };
      }
    }
    if (path.startsWith('/api/server-errors/')) {
      const e = errors[0];
      json = e;
      if (req.method() === 'POST') {
        if (q.get('expectedVersion') !== e.version) return route.fulfill({ status: 409, json: { error: '版本变化' } });
        Object.assign(e, { version: e.version + 'a', resolvedAt: path.endsWith('/resolve') ? 1000 : 0, seen: true });
        json = { ok: true };
      }
    }
    return route.fulfill({ json });
  });
  await page.goto('https://reports.test/admin/');
  await page.click('[data-goto-tab=errors]');
  await page.waitForSelector('[data-error]');
  return { page, reports, errors, reads, rollback() { legacy = true; } };
}

test('first visit stays highlighted, resolves and undoes immediately, then becomes seen', async t => {
  const { page, reports, errors } = await inbox(t);
  await page.waitForSelector('#nav-error-count[hidden]', { state: 'attached' });
  assert.deepEqual(reports.map(r => r.status), Array(4).fill('triaged'));
  assert.match(await page.innerText('#error-list'), /小周 \/ 书房电脑/);
  assert.doesNotMatch(await page.innerText('#error-list'), /ten_test|dev_test/);
  await page.click('[data-resolve="R-0"]');
  await page.waitForSelector('tr.is-resolved:first-child[data-error="R-0"]');
  assert.equal(await page.locator('.error-new').count(), 3);
  await page.click('[data-resolve="R-0"]');
  await page.waitForSelector('[data-error="R-0"]:not(.is-resolved)');
  assert.equal(reports[0].status, 'triaged');
  await page.click('#sidebar-nav [data-tab=overview]');
  await page.waitForSelector('#all-done');
  assert.equal(await page.locator('[data-goto-tab=errors]').count(), 0);
  await page.click('#sidebar-nav [data-tab=audit]');
  await page.click('#sub-nav [data-tab=errors]');
  await page.waitForSelector('[data-error]');
  assert.equal(await page.locator('.error-new').count(), 0);
  await page.press('[data-error="R-1"]', 'Enter');
  assert.equal(await page.isVisible('#report-version'), false);
  await page.fill('#report-note', '已联系');
  await page.click('#error-toggle');
  await page.waitForSelector('.is-resolved[data-error="R-1"]');
  assert.equal(reports[1].adminNote, '已联系');
  errors.push({ fingerprint: 'fp', version: 'a', component: 'test', message: '测试', firstSeen: 1000, lastSeen: 1000, count: 1, seen: false });
  errors.push({ ...errors[0], fingerprint: 'other' });
  await page.click('#btn-refresh');
  await page.waitForSelector('#nav-error-count:not([hidden])');
  await page.click('#error-tabs button:last-child');
  await page.waitForSelector('[data-error=fp] .error-new');
  await page.waitForSelector('#nav-error-count[hidden]', { state: 'attached' });
  await page.click('[data-resolve=fp]');
  await page.click('.is-resolved:first-child[data-error=fp] .error-title');
  await page.click('#error-save');
  await page.waitForSelector('[data-error=fp]:not(.is-resolved)');
  assert.equal(errors[0].resolvedAt, 0);
});

test('background, filtered, offscreen and unloaded records stay unread', async t => {
  const { page, reports, reads } = await inbox(t, 120);
  await page.waitForFunction(() => Number(document.querySelector('#nav-error-count').textContent) < 120);
  const initial = reads.flatMap(b => b.reports.map(r => r.id));
  assert.ok(initial.length > 0 && initial.length < 50);
  await page.evaluate(() => {
    Object.defineProperty(document, 'hidden', { configurable: true, value: true });
    document.dispatchEvent(new Event('visibilitychange'));
  });
  await page.selectOption('#error-kind', 'manual');
  await page.waitForSelector('tr:first-child[data-error="R-1"]');
  await page.locator('[data-error="R-99"]').scrollIntoViewIfNeeded();
  await page.waitForTimeout(100);
  assert.equal(reports[99].status, 'new');
  await page.evaluate(() => { delete document.hidden; document.dispatchEvent(new Event('visibilitychange')); });
  await page.waitForFunction(n => Number(document.querySelector('#nav-error-count').textContent) < n, 120 - initial.length);
  assert.equal(reports[99].status, 'triaged');
  await page.waitForFunction(() => document.querySelector('[data-error="R-99"]').getBoundingClientRect().top < innerHeight);
  assert.equal(reports[17].status, 'new');
  await page.click('[data-resolve="R-99"]');
  await page.waitForSelector('.is-resolved[data-error="R-99"]');
  assert.equal(reports[98].status, 'new');
  assert.equal(reports[101].status, 'new');
  await page.click('[data-resolve="R-99"]');
  await page.waitForSelector('[data-error="R-99"]:not(.is-resolved)');
  assert.equal(reports[99].status, 'triaged');
});

test('a filtered resolution stays on the page for undo and leaves after a filter change', async t => {
  const { page, reports } = await inbox(t);
  await page.waitForSelector('#nav-error-count[hidden]', { state: 'attached' });
  await page.selectOption('#error-filter', 'triaged');
  await page.waitForSelector('#error-list:not([inert]) [data-resolve="R-0"]');
  await page.click('[data-resolve="R-0"]');
  await page.waitForSelector('.is-resolved:first-child[data-error="R-0"]');
  await page.selectOption('#error-filter', 'resolved');
  await page.waitForFunction(() => document.querySelectorAll('tr[data-error]').length === 1);
  await page.click('[data-resolve="R-0"]');
  await page.waitForSelector('[data-error="R-0"]:not(.is-resolved)');
  assert.equal(reports[0].status, 'triaged');
  await page.selectOption('#error-filter', 'new');
  await page.waitForSelector('#error-list .empty');
});

test('paging New continues after the last loaded report even as seen rows leave the result', async t => {
  const { page } = await inbox(t, 130);
  await page.waitForFunction(() => Number(document.querySelector('#nav-error-count').textContent) < 130);
  await page.selectOption('#error-filter', 'new');
  await page.waitForSelector('#error-list:not([inert]) [data-page="1"]');
  const ids = () => page.locator('tr[data-error]').evaluateAll(rows => rows.map(r => r.dataset.error));
  const first = await ids();
  await page.click('[data-page="1"]');
  await page.waitForFunction(id => !document.querySelector('[data-error="' + id + '"]'), first[0]);
  assert.equal((await ids())[0], 'R-' + (Number(first.at(-1).slice(2)) + 1));
  await page.click('[data-page="-1"]');
  await page.waitForSelector('[data-error="' + first[0] + '"]');
  assert.deepEqual(await ids(), first);
});

const showPage = page => page.evaluate(() => {
  delete document.hidden;
  document.dispatchEvent(new Event('visibilitychange'));
});
const rowIDs = page => page.locator('tr[data-error]').evaluateAll(rows => rows.map(r => r.dataset.error));

for (const mobile of [false, true]) {
  test((mobile ? 'phone top' : 'desktop bottom') + ' edge waits for the whole title', async t => {
    const { page, reports } = await inbox(t, 40, { hidden: true });
    if (mobile) await page.setViewportSize({ width: 390, height: 844 });
    const title = page.locator('[data-error="R-15"] .error-title');
    await title.evaluate((el, mobile) => {
      const rect = el.getBoundingClientRect();
      window.scrollBy(0, mobile ? rect.bottom + 50 : rect.top - innerHeight - 1);
    }, mobile);
    await showPage(page);
    await page.waitForFunction(() => Number(document.querySelector('#nav-error-count').textContent) < 40);
    const box = await title.boundingBox();
    assert.ok(mobile ? box.y + box.height < 0 : box.y >= 900);
    assert.equal(reports[15].status, 'new');
    await title.evaluate((el, mobile) => {
      const rect = el.getBoundingClientRect();
      window.scrollBy(0, mobile ? rect.top + 5 : rect.bottom - innerHeight - 5);
    }, mobile);
    await page.waitForTimeout(100);
    assert.equal(reports[15].status, 'new');
    const read = page.waitForRequest(req => req.url().endsWith('/seen') && req.postDataJSON().reports.some(r => r.id === 'R-15'));
    await title.evaluate(el => el.scrollIntoView({ block: 'center' }));
    await read;
  });
}

test('resolve in place without skipping the 51st row, reorder only on refresh', async t => {
  const { page } = await inbox(t, 51);
  const first = await rowIDs(page);
  const top = await page.evaluate(() => scrollY);
  await page.click('[data-resolve="R-0"]');
  await page.waitForSelector('.is-resolved[data-error="R-0"]');
  const position = await page.evaluate(() => scrollY);
  const after = await rowIDs(page);
  await page.click('[data-page="1"]');
  await page.waitForSelector('tr[data-error]:only-child');
  assert.deepEqual(await rowIDs(page), ['R-50']);
  assert.deepEqual(after, first);
  assert.equal(position, top);
  await page.click('[data-page="-1"]');
  await page.waitForSelector('[data-error="R-0"]');
  assert.deepEqual(await rowIDs(page), first);
  await page.click('#btn-refresh');
  await page.waitForSelector('[data-error="R-50"]');
  assert.deepEqual(await rowIDs(page), [...first.slice(1), 'R-50']);
});

for (const legacy of [true, false]) {
  test('legacy pagination reaches row 51 ' + (legacy ? 'without order' : 'after rollback mid-visit'), async t => {
    const { page, rollback } = await inbox(t, 51, { legacy });
    if (!legacy) rollback();
    await page.click('[data-page="1"]');
    await page.waitForSelector('[data-error="R-50"]');
    assert.deepEqual(await rowIDs(page), ['R-50']);
    await page.click('[data-page="-1"]');
    await page.click('[data-resolve="R-0"]');
    await page.waitForSelector('.is-resolved[data-error="R-0"]');
    await page.click('[data-page="1"]');
    await page.waitForSelector('[data-error="R-50"]');
  });
}

test('manual refresh rebuilds New, failed acknowledgement retries', async t => {
  const { page, reports, reads } = await inbox(t, 4, { failReads: 1 });
  await page.waitForFunction(() => document.querySelector('#nav-error-count').textContent === '4');
  await page.waitForTimeout(100);
  assert.equal(reads.length, 1);
  assert.equal(reports[0].status, 'new');
  await page.evaluate(() => document.dispatchEvent(new Event('visibilitychange')));
  await page.waitForSelector('#nav-error-count[hidden]', { state: 'attached' });
  assert.equal(reports[0].status, 'triaged');
  reports.unshift({ ...reports[0], id: 'R-first', status: 'new', version: 1 });
  const seen = page.waitForResponse(r => r.url().endsWith('/seen') && r.status() === 200);
  await page.selectOption('#error-filter', 'new');
  await page.waitForSelector('[data-error="R-first"]');
  await seen;
  assert.equal(reports[0].status, 'triaged');
  reports.unshift({ ...reports[0], id: 'R-next', status: 'new', version: 1 });
  await page.click('#btn-refresh');
  await page.waitForSelector('[data-error="R-next"]');
  assert.deepEqual(await rowIDs(page), ['R-next']);
});

test('failed list poll keeps scroll and suspends reads until recovery', async t => {
  const { page, reports } = await inbox(t, 50);
  await page.evaluate(() => window.scrollTo(0, document.body.scrollHeight));
  await page.waitForTimeout(150);
  const top = await page.evaluate(() => scrollY);
  assert.ok(top > 1000);
  await page.route('**/api/reports?*', route => route.fulfill({ status: 503, json: { error: '读取失败' } }), { times: 1 });
  await page.evaluate(() => document.querySelector('#btn-refresh').click());
  await page.getByText('读取失败', { exact: true }).first().waitFor();
  assert.equal((await rowIDs(page)).length, 50);
  assert.equal(await page.evaluate(() => scrollY), top);
  await page.locator('[data-error="R-23"]').scrollIntoViewIfNeeded();
  await page.waitForTimeout(100);
  assert.equal(reports[23].status, 'new');
  const read = page.waitForRequest(req => req.url().endsWith('/seen') && req.postDataJSON().reports.some(r => r.id === 'R-23'));
  await page.evaluate(() => document.querySelector('#btn-refresh').click());
  await read;
});
