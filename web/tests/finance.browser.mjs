// Offline screenshot and interaction regression against the shipped admin modules.
import assert from 'node:assert/strict';
import { createRequire } from 'node:module';
const { chromium, webkit } = createRequire(import.meta.url)('playwright-core');
const shots = process.env.FINANCE_SHOTS;
const browser =
  process.env.FINANCE_BROWSER === 'webkit'
    ? await webkit.launch({ executablePath: process.env.WEBKIT_PATH })
    : await chromium.launch({ executablePath: process.env.CHROMIUM_PATH });
const errors = [],
  writes = [];
const cards = [1, 2, 3].map((n, i) => ({ id: 'sample-0' + n, pool: i === 2, cost: { amount: null, version: 0 } }));
const accounts = cards.map((c) => ({
  ...c,
  email: c.id + '@example.invalid',
  status: 'ready',
  planType: 'plus',
  serviceDays: 28,
  createdAt: '2026-12-01T00:00:00Z',
}));
const snapshot = {
  role: 'platform',
  accountLoginFlows: true,
  clientLogin: 'all',
  summary: {},
  tenants: [],
  pools: [],
  devices: [],
  auditLogs: [],
  tokenEvents: [],
  grants: [],
  swapRequests: [],
  serverTime: '2026-12-27T04:00:00Z',
  exclusiveAccounts: accounts.slice(0, 2),
  accounts: accounts.slice(2),
};
function days(month, values, total) {
  const s = values.reduce((a, b) => a + b, 0);
  let remaining = total;
  return Object.fromEntries(
    values.map((v, i) => {
      const profit = i === values.length - 1 ? remaining : Math.round((v * total) / s);
      remaining -= profit;
      return [month + '-' + String(i + 1).padStart(2, '0'), { profit, income: profit * 2, cost: profit, loss: 0 }];
    }),
  );
}
const products = [
  ['独享 · 标准版', 36, 432000, 192000, 12000],
  ['独享 · 进阶版', 12, 306000, 126000, 16000],
  ['标准版续费', 18, 162000, 42000, 0],
  ['直接分配', 2, 30000, 12000, 0],
].map(([name, sold, income, account, loss]) => ({
  name,
  sold,
  income,
  account,
  loss,
  profit: income - account - loss,
}));
const losses = [
  ['24', '031', '示例单 18', '封号 · 自动补发', 22000, 6000],
  ['16', '024', '示例单 12', '登录失效 · 手动补发', 12000, 0],
  ['08', '009', '', '库存过期', 8000, 0],
].map(([d, id, order, reason, gross, recovered]) => ({
  id: '独享 ' + id,
  order,
  reason,
  cost: { amount: gross },
  lost: '2026-12-' + d,
  gross,
  recovered,
  link: order ? { kind: 'match', ref: 'm' + id } : null,
}));
const entries = [
  ['云主机', '服务器', '20', 'month', 32000],
  ['活动物料', '推广', '15', '', 10000],
  ['域名续费', '域名', '02', 'year', 3800],
].map(([name, category, d, repeat, amount]) => ({
  name,
  kind: 'expense',
  category,
  id: 'fin_example_' + d,
  version: 1,
  day: repeat === 'month' ? d : repeat === 'year' ? '12-' + d : '2026-12-' + d,
  period: repeat === 'month' ? '2026-12' : repeat === 'year' ? '2026' : undefined,
  date: '2026-12-' + d,
  repeat,
  amount,
}));
const report = {
  from: '2026-12-01',
  to: '2026-12-27',
  inventory: 126000,
  missing: 3,
  products,
  losses,
  entries,
  categories: ['服务器', '域名', '代理', '推广', '人工', '其他'],
  total: {
    profit: 410000,
    income: 938000,
    cost: 528000,
    account: 372000,
    pool: 69000,
    other: 45800,
    fees: 5200,
    loss: 36000,
    recovered: 6000,
    bonus: 24000,
    otherIncome: 8000,
  },
  days: days(
    '2026-12',
    [
      82, 114, 160, 115, 177, 198, 165, 55, 128, 161, 200, 187, 140, 127, 203, 102, 147, 212, 237, 180, 141, 175,
      224, 67, 151, 209, 230,
    ],
    410000,
  ),
  previous: {
    from: '2026-11-01',
    to: '2026-11-27',
    total: { profit: 360000, income: 860000, cost: 500000, loss: 42000 },
    days: days(
      '2026-11',
      [
        93, 137, 104, 82, 119, 172, 128, 99, 147, 129, 156, 140, 121, 112, 119, 181, 131, 151, 184, 147, 128, 118,
        154, 151, 108, 148, 164,
      ],
      360000,
    ),
  },
};
let mode = 'normal',
  failCost = false;
try {
  const page = await browser.newPage({
    offline: true,
    locale: 'zh-CN',
    viewport: { width: 1320, height: 900 },
    deviceScaleFactor: 1.5,
    reducedMotion: 'reduce',
  });
  page.setDefaultTimeout(4500);
  page.on('pageerror', (e) => {
    errors.push(e.message);
    console.error(e.message);
  });
  await page.route('**/*', async (route) => {
    const req = route.request(),
      url = new URL(req.url()),
      path = url.pathname;
    if (url.origin !== 'https://admin.test') {
      errors.push(url.origin);
      return route.abort();
    }
    if (!path.startsWith('/api/'))
      return route.fulfill({
        path: new URL('..' + (path === '/admin/' ? '/admin/index.html' : path), import.meta.url).pathname,
      });
    const send = (json, status = 200) => route.fulfill({ json, status });
    if (path === '/api/state') return send(snapshot);
    if (path === '/api/accounts/import')
      return send({
        imported: [
          { index: 1, accountId: 'demo-pool-1' },
          { index: 3, accountId: 'demo-pool-3' },
        ],
        failed: [{ index: 2, error: '未导入' }],
      });
    if (path !== '/api/admin/finance') return send({});
    if (req.method() === 'POST') {
      writes.push(req.postDataJSON().items);
      if (failCost) {
        failCost = false;
        return send({ error: '成本保存失败' }, 409);
      }
      return send({ ok: true });
    }
    if (url.searchParams.get('view') === 'accounts') {
      const id = url.searchParams.get('id');
      if (id && mode === 'resold')
        return send({
          cards: [
            {
              id,
              direct: true,
              cost: { amount: 3000, version: 1 },
              sales: [
                { amount: 8000, version: 1, ref: 'example-first', day: '2026-11-08' },
                { amount: null, version: 0, ref: 'example-next', day: '2026-12-10' },
              ],
            },
          ],
          total: 1,
        });
      if (id)
        return send({ cards: [{ id, cost: { amount: null }, direct: true, sale: { amount: null } }], total: 1 });
      return send({ cards, total: cards.length });
    }
    if (mode === 'matched')
      return send({
        ...report,
        losses: [
          {
            ...losses[0],
            link: { kind: 'match', name: '封号', ref: 'example', account: 'sample-01', version: 2 },
            match: {
              ref: 'example',
              order: '示例单 02',
              version: 2,
              choices: [
                { id: 'sample-01', assigned: '2026-12-08' },
                { id: 'sample-02', assigned: '2026-12-09' },
              ],
            },
          },
          { ...losses[0], noCharge: true, cost: { amount: null } },
        ],
      });
    if (mode === 'negative') {
      const days = { ...report.days, '2026-12-03': { profit: -22666 } };
      return send({ ...report, days });
    }
    if (mode === 'multiple')
      return send({
        ...report,
        issues: [
          {
            day: '2026-12-12',
            ref: 'multiple',
            order: '示例单 02',
            choices: [
              { id: 'sample-01', assigned: '2026-12-08' },
              { id: 'example-048173', deleted: true, assigned: '2026-12-09' },
            ],
          },
        ],
      });
    if (mode === 'pending')
      return send({
        ...report,
        issues: [
          {
            day: '2026-12-12',
            ref: 'example',
            order: '示例单 02',
            choices: [{ id: 'sample-01', assigned: '2026-12-08' }],
          },
        ],
      });
    if (mode === 'error') return send({ error: '财务数据加载失败' }, 503);
    if (mode === 'empty') return send({ ...report, days: {}, inventory: 0 });
    return send(report);
  });
  const click = (s) => page.locator(s).first().click();
  const fin = (k) => click('[data-fin="' + k + '"]');
  const save = () => click('[form="fin-form"]');
  const close = () => click('#modal-close');
  const shot = async (name, fullPage = false) => {
    await page.locator('#toast-region .toast').first().waitFor({ state: 'detached', timeout: 7000 });
    await page.waitForTimeout(280);
    assert.equal(await page.evaluate(() => document.documentElement.scrollWidth > innerWidth), false, name);
    if (shots)
      await page.screenshot({
        path: shots + '/' + name + '.png',
        fullPage,
        animations: 'disabled',
        timeout: 15000,
      });
  };
  await page.goto('https://admin.test/admin/');
  await click('[data-tab="finance"]');
  await page.waitForSelector('.fin-metrics');
  await shot('home', true);
  assert.deepEqual(await page.locator('.fin-scale').allTextContents(), ['250', '125', '0']);
  assert.equal(await page.locator('.fin-zero').count(), 1);
  assert.equal(await page.locator('.fin-metrics strong').first().innerText(), '¥4,100.00');
  await page.locator('[data-grain]').selectOption({ label: '按月' });
  await page.locator('[data-grain]').selectOption({ label: '按天' });
  await page.locator('.trace__plot').press('ArrowLeft');
  await page.locator('.trace__plot').press('Escape');
  await page.locator('.trace__plot').blur();
  await page.emulateMedia({ colorScheme: 'dark' });
  await shot('dark', true);
  await page.emulateMedia({ colorScheme: 'light' });
  await page.setViewportSize({ width: 390, height: 844 });
  await shot('mobile', true);
  await page.setViewportSize({ width: 320, height: 750 });
  await shot('narrow', true);
  assert.equal(
    await page.locator('.fin-range button').evaluateAll((bs) => new Set(bs.map((b) => b.offsetTop)).size),
    1,
  );
  await page.setViewportSize({ width: 1180, height: 850 });
  await fin('loss');
  await shot('loss');
  await fin('recover');
  await page.fill('[name="amount"]', '20.50');
  await shot('recovery');
  await close();
  await click('#page-back');
  await fin('missing');
  await page.fill('[name="uniform"]', '60');
  await click('[data-uniform]');
  await page.locator('[data-cost]').last().fill('0.00');
  await shot('batch');
  await save();
  await page.waitForSelector('#fin-form', { state: 'detached' });
  assert.deepEqual(
    writes.at(-1).map((v) => v.amount),
    [6000, 6000, 0],
  );
  await click('#btn-primary-cta');
  await page.fill('[name="name"]', '云主机');
  await page.fill('[name="amount"]', '320.00');
  await page.selectOption('[name="repeat"]', 'month');
  await shot('cost');
  await save();
  await page.waitForSelector('#fin-form', { state: 'detached' });
  assert.equal(writes.at(-1)[0].amount, 32000);
  await fin('fee');
  await page.fill('[name="amount"]', '0.50');
  await shot('fee');
  await close();
  await fin('edit');
  assert.equal(await page.locator('[name="repeat"]').isDisabled(), true);
  await page.selectOption('[name="scope"]', 'future');
  await page.fill('[name="amount"]', '330.00');
  await shot('series');
  await save();
  await page.waitForSelector('#fin-form', { state: 'detached' });
  assert.equal(writes.at(-1).length, 1);
  const [next] = writes.at(-1);
  assert.equal(next.id, entries[0].id);
  assert.equal(next.amount, 33000);
  assert.equal(next.day, '20');
  assert.equal(next.scope, 'future');
  assert.equal(next.period, '2026-12');
  assert.equal(next.repeat, 'month');
  await fin('edit');
  await page.fill('[name="day"]', '2026-11-30');
  await save();
  await page.waitForSelector('#fin-form', { state: 'detached' });
  assert.equal(writes.at(-1)[0].period, '2026-12');
  assert.equal(writes.at(-1)[0].day, '2026-11-30');
  assert.equal(writes.at(-1)[0].scope, 'single');
  await page.locator('[data-fin="edit"]').nth(1).click();
  assert.equal(await page.locator('[name="repeat"]').isDisabled(), true);
  await close();
  await page.locator('[data-fin="edit"]').nth(2).click();
  await page.selectOption('[name="scope"]', 'series');
  await page.selectOption('[name="month"]', '02');
  assert.equal(await page.locator('[name="day"] option').count(), 29);
  await page.selectOption('[name="day"]', '29');
  await page.setViewportSize({ width: 390, height: 844 });
  await shot('year');
  await page.setViewportSize({ width: 320, height: 750 });
  await page.emulateMedia({ colorScheme: 'dark' });
  await shot('year-dark');
  assert.ok(await page.locator('select[name="day"]').evaluate((el) => el.clientWidth >= 95));
  await page.emulateMedia({ colorScheme: 'light' });
  await page.setViewportSize({ width: 1180, height: 850 });
  await save();
  await page.waitForSelector('#fin-form', { state: 'detached' });
  assert.equal(writes.at(-1)[0].day, '02-29');
  assert.equal(writes.at(-1)[0].scope, 'series');
  assert.equal(writes.at(-1)[0].period, '2026');
  await fin('edit');
  await click('[data-fin="stop"]');
  const stopYear = page.locator('#fin-form select[name="year"]');
  const stopMonth = page.locator('#fin-form select[name="month"]');
  assert.equal(await stopYear.inputValue(), '2027');
  assert.equal(await stopMonth.inputValue(), '01');
  assert.equal(await stopMonth.locator('option').count(), 12);
  await shot('stop');
  await stopYear.selectOption('2028');
  await stopMonth.selectOption('03');
  await save();
  await page.waitForSelector('#fin-form', { state: 'detached' });
  assert.equal(writes.at(-1)[0].scope, 'stop');
  assert.equal(writes.at(-1)[0].period, '2028-03');
  await page.locator('[data-fin="edit"]').nth(2).click();
  await fin('stop');
  assert.equal(await stopMonth.count(), 0);
  assert.equal(await stopYear.inputValue(), '2027');
  await stopYear.selectOption('2029');
  await save();
  await page.waitForSelector('#fin-form', { state: 'detached' });
  assert.equal(writes.at(-1)[0].period, '2029');
  assert.equal(writes.at(-1)[0].scope, 'stop');
  await fin('edit');
  await page.selectOption('[name="scope"]', 'series');
  await fin('delete');
  await page.check('#fin-form input[type="checkbox"]');
  await save();
  await page.waitForSelector('#fin-form', { state: 'detached' });
  assert.equal(writes.at(-1)[0].scope, 'series');
  assert.equal(writes.at(-1)[0].deleted, true);
  mode = 'pending';
  await click('#btn-refresh');
  await fin('match');
  const accountSelect = page.locator('select[name="account"]');
  assert.equal(await accountSelect.inputValue(), 'sample-01');
  assert.match(await accountSelect.innerText(), /sample-01@example.invalid · 2026-12-08/);
  await page.selectOption('[name="reason"]', '封号');
  await shot('confirm');
  await save();
  await page.waitForSelector('#fin-form', { state: 'detached' });
  assert.equal(writes.at(-1)[0].ref, 'example');
  assert.equal(writes.at(-1)[0].name, '封号');
  mode = 'multiple';
  await click('#btn-refresh');
  await fin('match');
  assert.equal(await accountSelect.inputValue(), '');
  assert.match(await accountSelect.innerText(), /已删除 · 尾号 048173 · 2026-12-09/);
  await accountSelect.selectOption('example-048173');
  await page.selectOption('[name="reason"]', '其他');
  await page.fill('[name="other"]', '示例原因');
  await save();
  await page.waitForSelector('#fin-form', { state: 'detached' });
  assert.equal(writes.at(-1)[0].name, '示例原因');
  assert.equal(writes.at(-1)[0].account, 'example-048173');
  await fin('reason');
  assert.equal(await page.locator('select[name="reason"]').inputValue(), '封号');
  await close();
  mode = 'matched';
  await click('#btn-refresh');
  await fin('reason');
  await page.selectOption('[name="account"]', 'sample-02');
  await shot('correct');
  await save();
  await page.waitForSelector('#fin-form', { state: 'detached' });
  assert.equal(writes.at(-1)[0].account, 'sample-02');
  assert.equal(writes.at(-1)[0].version, 2);
  await fin('reason');
  await fin('undo');
  assert.equal((await page.locator('#fin-form').innerText()).trim(), '');
  await save();
  await page.waitForSelector('#fin-form', { state: 'detached' });
  assert.equal(writes.at(-1)[0].deleted, true);
  mode = 'negative';
  await click('#btn-refresh');
  await page.locator('.fin-scale', { hasText: '-250' }).waitFor();
  assert.deepEqual(await page.locator('.fin-scale').allTextContents(), ['250', '0', '-250']);
  assert.equal(await page.locator('.fin-zero').evaluate((el) => el.style.top), '50%');
  mode = 'error';
  await click('#btn-refresh');
  await page.waitForSelector('[data-fin="retry"]');
  await shot('error');
  mode = 'empty';
  await fin('retry');
  await page.getByText('这段时间没有收支').waitFor();
  await shot('empty');
  await click('[data-tab="accounts"]');
  await click('[data-account-open]');
  await fin('account');
  await page.fill('[name="sale"]', '75.00');
  await shot('direct');
  await save();
  await page.waitForSelector('#fin-form', { state: 'detached' });
  assert.deepEqual(
    writes.at(-1).map((v) => [v.kind, v.amount]),
    [['sale', 7500]],
  );
  mode = 'resold';
  await fin('account');
  await page.fill('[name="sale1"]', '45');
  await shot('resold');
  await save();
  await page.waitForSelector('#fin-form', { state: 'detached' });
  assert.deepEqual(
    writes.at(-1).map((v) => [v.kind, v.amount, v.ref]),
    [['sale', 4500, 'example-next']],
  );
  await fin('account');
  await fin('payment');
  await page.fill('[name="amount"]', '8');
  await save();
  await page.waitForSelector('#fin-form', { state: 'detached' });
  assert.equal(writes.at(-1)[0].kind, 'recovery');
  await click('[data-account-close]');
  await click('#btn-primary-cta');
  await click('#add-exclusive');
  await page.fill('[name="cost"]', '60.00');
  await page.selectOption('#exclusive-plan', 'plus');
  await shot('account');
  await close();
  await click('#btn-primary-cta');
  await click('#add-pool');
  await page.fill('[name="cost"]', '60.00');
  await shot('pool');
  await click('[data-login-method="import"]');
  await page.fill('#imp-payload', '[{"dummy":1},{"dummy":2},{"dummy":3}]');
  await click('#login-start');
  await page.waitForSelector('#imp-save-cost');
  const rows = page.locator('[data-cost]');
  assert.equal(await rows.count(), 2);
  assert.equal(await rows.first().inputValue(), '60.00');
  await rows.last().fill('15.00');
  // Force a real state refresh during cost entry, even though the normal
  // poller pauses while a new-account dialog is open. Track node lifetime
  // across refresh, screenshot and a rejected write, not just visibility.
  await page.evaluate(() => {
    const save = document.querySelector('#imp-save-cost');
    window.costTrace = { clicks: 0, removed: false };
    save.addEventListener('click', () => window.costTrace.clicks++);
    const observer = new MutationObserver(() => {
      if (!save.isConnected) {
        window.costTrace.removed = true;
        observer.disconnect();
      }
    });
    observer.observe(document, { childList: true, subtree: true });
  });
  const refreshed = page.waitForResponse((r) => new URL(r.url()).pathname === '/api/state');
  await page.evaluate(() => document.querySelector('#btn-refresh').click());
  await refreshed;
  await page.waitForSelector('#btn-refresh:enabled');
  await shot('pool-batch');
  assert.deepEqual(await page.evaluate(() => window.costTrace), { clicks: 0, removed: false });
  failCost = true;
  await click('#imp-save-cost');
  await page.locator('#account-login-error').waitFor({ state: 'visible' });
  assert.deepEqual(await page.evaluate(() => window.costTrace), { clicks: 1, removed: false });
  assert.equal(await rows.last().inputValue(), '15.00');
  await click('#imp-save-cost');
  await page.waitForSelector('#imp-save-cost', { state: 'detached' });
  assert.equal(await page.locator('#account-login-error').isVisible(), false);
  assert.deepEqual(
    writes.at(-1).map((v) => [v.account, v.amount]),
    [
      ['demo-pool-1', 6000],
      ['demo-pool-3', 1500],
    ],
  );
  await close();
  assert.deepEqual(await page.evaluate(() => window.costTrace), { clicks: 2, removed: true });
  await click('#btn-primary-cta');
  await click('#add-pool');
  await click('[data-login-method="import"]');
  await page.fill('#imp-payload', '[{"dummy":1},{"dummy":2},{"dummy":3}]');
  await click('#login-start');
  await page.waitForSelector('#imp-save-cost');
  const closedRefresh = page.waitForRequest((r) => new URL(r.url()).pathname === '/api/state', { timeout: 1600 });
  await close();
  await closedRefresh;
  assert.deepEqual(errors, []);
  console.log('Finance browser passed');
} finally {
  await browser.close();
}
