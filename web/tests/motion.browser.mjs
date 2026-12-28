// Optional: NODE_PATH pointing at playwright-core, node --test web/tests/motion.browser.mjs.
// No server, cookies or external requests. Only the local frontend modules run.
import { test, before, after, beforeEach, afterEach } from 'node:test';
import assert from 'node:assert/strict';
import { createRequire } from 'node:module';
import { readFile } from 'node:fs/promises';

let browser, page, errors;
before(async () => {
  const engine = createRequire(import.meta.url)('playwright-core')[process.env.ENGINE || 'chromium'];
  browser = await engine.launch();
});
after(() => browser?.close());
beforeEach(async () => {
  errors = [];
  page = await browser.newPage({ viewport: { width: 375, height: 650 } });
  page.on('pageerror', error => errors.push(error.message));
  await page.route('**/*', route => {
    const url = new URL(route.request().url());
    if (url.origin !== 'https://motion.test') return route.abort();
    if (url.pathname === '/') return route.fulfill({ contentType: 'text/html', body: `<!doctype html><meta charset="utf-8">
      <link rel="stylesheet" href="/tokens.css"><link rel="stylesheet" href="/styles.css"><link rel="stylesheet" href="/portal.css">
      <main></main><button class="btn" id="launch">打开</button>
      <dialog class="modal"><h2 class="modal__title"></h2><div class="modal__body"></div><div class="modal__foot"></div></dialog>` });
    if (!/^\/(admin\/)?[a-z-]+\.(js|css)$/.test(url.pathname)) return route.abort();
    return readFile(new URL('..' + url.pathname, import.meta.url)).then(body =>
      route.fulfill({ body, contentType: url.pathname.endsWith('.js') ? 'text/javascript' : 'text/css' }));
  });
  await page.goto('https://motion.test/');
  await page.evaluate(async () => {
    const { createModalController } = await import('/modal.js');
    const { startMotion } = await import('/motion.js');
    startMotion();
    const dialog = document.querySelector('dialog'), [title, body, foot] = dialog.children;
    window.controller = createModalController({ dialog, title, body, foot }, { deliberate: 0 });
    window.root = document.querySelector('main');
  });
});
afterEach(async () => { await page?.close(); assert.deepEqual(errors, []); });

test('closing drops form values and actions, reopening keeps its own focus and fields', async () => {
  await page.evaluate(() => {
    document.querySelector('#launch').focus();
    controller.open({ title: '测试', bodyHTML: '<form id="demo"><input class="input" type="password"><button data-action="demo">操作</button></form>' });
    document.querySelector('input').value = 'sample';
  });
  if (process.env.SHOT) await page.screenshot({ path: process.env.SHOT });
  assert.deepEqual(await page.evaluate(() => {
    controller.close();
    const result = [document.forms.length, !!document.querySelector('[data-action]'),
      document.querySelector('input')?.value || '', document.activeElement.id];
    controller.open({ title: '新窗口', bodyHTML: '<input id="next" autofocus>' });
    return result;
  }), [0, false, '', 'launch']);
  await page.waitForTimeout(400);
  assert.equal(await page.evaluate(() => document.activeElement.id), 'next');
});

test('a cancelled verification cannot own a new submit button or finish a later verification', async () => {
  assert.deepEqual(await page.evaluate(async () => {
    const { createVerifier } = await import('/session.js');
    const { api } = await import('/api.js');
    let finish;
    api.verifySession = () => new Promise(resolve => { finish = resolve; });
    const verify = createVerifier(() => true);
    const first = verify();
    document.querySelector('#verify-value').value = 'sample';
    document.querySelector('dialog[open] [type=submit]').click();
    document.querySelector('[data-cancel]').click();
    await first;
    const second = verify(), form = document.querySelector('dialog[open] form');
    const state = [document.querySelectorAll('#verify-value').length, document.querySelector('dialog[open] [type=submit]').form === form];
    finish();
    await Promise.resolve();
    return [...state, verify() === second];
  }), [1, true, true]);
});

test('an earlier session cannot append orders after reset while the new first page is pending', async () => {
  const result = await page.evaluate(async () => {
    const { createShop } = await import('/shop.js'), { api } = await import('/api.js');
    let more;
    api.shop = async () => ({ products: [] });
    api.wallet = async () => ({ wallet: { cash: 0, bonus: 0 }, topups: [], entries: [] });
    api.orders = async () => ({ orders: [{ id: 'old', name: '旧', status: 'queued' }], next: 10 });
    const shop = createShop({ root, toast() {} });
    shop.show('orders');
    const flush = () => new Promise(resolve => setTimeout(resolve, 0));
    await flush();
    root.querySelector('[data-bills=orders]').click();
    api.orders = ({ before }) => new Promise(resolve => { if (before) more = resolve; });
    root.querySelector('[data-more-orders]').click();
    shop.reset();
    shop.show('orders');
    more({ orders: [{ id: 'previous', name: '旧订单', status: 'queued' }], next: 0 });
    await flush();
    return root.textContent;
  });
  assert.doesNotMatch(result, /旧订单/);
});

test('a remembered page can be looked at but not used until it has been read again', async () => {
  const result = await page.evaluate(async () => {
    const { createShop } = await import('/shop.js'), { api } = await import('/api.js');
    api.shop = async () => ({ products: [], wallet: { cash: 0, bonus: 0 } });
    api.orders = async ({ status }) => ({ orders: status ? [] : [{ id: 'queued', name: '测试单', status: 'queued' }] });
    api.wallet = async () => ({ wallet: { cash: 0, bonus: 0 }, topups: [], entries: [] });
    let opened = '';
    const shop = createShop({ root, toast() {}, open: (_, body) => { opened = body; } });
    const flush = () => new Promise(resolve => setTimeout(resolve, 0));
    const press = async () => { root.querySelector('[data-cancel-order]').click(); await flush(); const was = opened; opened = ''; return /测试单/.test(was); };
    shop.show('orders');
    await flush();
    root.querySelector('[data-bills=orders]').click();
    shop.show('shop');
    await flush();
    const read = api.wallet;
    let answer;
    api.wallet = () => new Promise(resolve => { answer = async () => resolve(await read({})); });
    shop.show('orders');
    await flush();
    const before = [root.inert, root.classList.contains('is-stale'), await press()];
    await new Promise(resolve => setTimeout(resolve, 350));
    before.push(root.classList.contains('is-stale'));
    await answer();
    await flush();
    return [...before, root.inert, root.classList.contains('is-stale'), await press()];
  });
  assert.deepEqual(result, [true, false, false, true, false, false, true]);
});

test('a top-up that failed is sent as the same request until the wallet is read again, and a pause takes effect even while creating a payment', async () => {
  const result = await page.evaluate(async () => {
    const { createShop } = await import('/shop.js'), { api } = await import('/api.js');
    const wallet = { cash: 10, bonus: 0 };
    let paused = false, fail;
    const ids = [];
    api.shop = async () => ({ wallet, canTopup: true, topupMin: 100, topupMax: 50000, paused });
    api.wallet = async () => ({ wallet, topups: [], entries: [] });
    api.orders = async () => ({ orders: [], next: 0 });
    api.createTopup = ({ idem }) => new Promise((resolve, reject) => { ids.push(idem); fail = () => reject(Error('offline')); });
    window.open = () => null;
    const shop = createShop({ root, toast() {} });
    const flush = () => new Promise(resolve => setTimeout(resolve, 0));
    const lose = async () => { for (let i = 0; i < 2; i++) { fail(); await flush(); } }; // each one is asked for again at once
    shop.show('wallet');
    await flush();
    const button = root.querySelector('[type=submit]');
    root.querySelector('input').value = '10';
    button.click();
    await lose();
    button.click();
    await lose();
    shop.show('wallet');
    await flush();
    button.click();
    paused = true;
    shop.show('wallet');
    await flush();
    await lose();
    return [ids.length, new Set(ids.slice(0, 4)).size, ids[3] === ids[4], root.querySelector('[type=submit]').disabled];
  });
  assert.deepEqual(result, [6, 1, false, true]);
});

test('bill filters and late orders cannot leave the previous payment clickable after a new one is made', async () => {
  const result = await page.evaluate(async () => {
    const { createShop } = await import('/shop.js'), { api } = await import('/api.js');
    const payment = (no, amount) => ({ no, amount, status: 'pending', createdAt: '2029-12-31', expiresAt: '2030-01-01' });
    const flush = () => new Promise(resolve => setTimeout(resolve, 0));
    const shop = createShop({ root, now: () => 0, toast() {} });
    const seen = [];
    window.open = () => null;
    api.shop = async () => ({ products: [], canTopup: true, topupMin: 100, topupMax: 5000 });
    for (const redraw of ['filter', 'orders']) {
      let finish, created, reads = 0;
      api.orders = () => new Promise(resolve => { finish = () => resolve({ orders: [] }); });
      api.wallet = async () => ++reads === 1 ? { wallet: { cash: 0, bonus: 0 }, entries: [], topups: [payment('old', 100)] } : new Promise(() => {});
      api.createTopup = () => new Promise(resolve => { created = () => resolve({ topup: payment('new', 200) }); });
      shop.reset(); shop.show('wallet'); await flush();
      root.querySelector('#topup-amount').value = '2';
      root.querySelector('#topup-form button').click();
      if (redraw === 'filter') root.querySelector('[data-bills=orders]').click();
      else finish();
      await flush();
      created(); await flush();
      finish(); await flush();
      seen.push(root.querySelector('#topup-status a')?.getAttribute('href'), root.querySelector('[data-check-topup]')?.dataset.checkTopup, reads);
    }
    return seen;
  });
  assert.deepEqual(result, ['/pay/new', 'new', 1, '/pay/new', 'new', 1]);
});

test('creating a payment during a refresh cannot strand the orders filter in loading', async () => {
  const result = await page.evaluate(async () => {
    const { createShop } = await import('/shop.js'), { api } = await import('/api.js');
    const flush = () => new Promise(resolve => setTimeout(resolve, 0));
    const shop = createShop({ root, now: () => 0, toast() {} });
    let created, refreshing = false;
    const delayed = [];
    const wait = value => new Promise(resolve => delayed.push(() => resolve(value)));
    window.open = () => null;
    api.shop = async () => ({ products: [], canTopup: true, topupMin: 100, topupMax: 5000 });
    api.orders = () => wait({ orders: [{ id: 'a', name: '测试订单', status: 'queued' }] });
    api.wallet = async () => {
      const data = { wallet: { cash: 0, bonus: 0 }, entries: [], topups: [] };
      return refreshing ? wait(data) : data;
    };
    api.createTopup = () => new Promise(resolve => { created = () => resolve({
      topup: { no: 'new', amount: 200, status: 'pending', expiresAt: '2030-01-01' },
    }); });
    shop.show('wallet'); await flush();
    root.querySelector('#topup-amount').value = '2';
    root.querySelector('#topup-form button').click();
    root.querySelector('[data-bills=orders]').click();
    refreshing = true;
    shop.show('wallet');
    created(); await flush();
    delayed.forEach(done => done()); await flush();
    return [root.querySelector('#topup-status a')?.getAttribute('href'),
      root.querySelector('[data-cancel-order]')?.dataset.cancelOrder, !!root.querySelector('#bill-list .is-late')];
  });
  assert.deepEqual(result, ['/pay/new', 'a', false]);
});

test('orders arriving during bill pagination keep the next page and the same top-up retry', async () => {
  const result = await page.evaluate(async () => {
    const { createShop } = await import('/shop.js'), { api } = await import('/api.js');
    const flush = () => new Promise(resolve => setTimeout(resolve, 0));
    const entry = id => ({ id, at: '2026-12-12', kind: 'adjust', cash: 100, bonus: 0 });
    const keys = [];
    let finish, older;
    window.open = () => null;
    api.shop = async () => ({ products: [], canTopup: true, topupMin: 100, topupMax: 5000 });
    api.orders = () => new Promise(resolve => { finish = () => resolve({ orders: [] }); });
    api.wallet = async ({ before }) => before ? new Promise(resolve => { older = () => resolve({ entries: [entry(1)] }); })
      : { wallet: { cash: 0, bonus: 0 }, entries: Array.from({ length: 50 }, (_, i) => entry(51 - i)), topups: [] };
    api.createTopup = async ({ idem }) => { keys.push(idem); throw Error('offline'); };
    const shop = createShop({ root, toast() {} });
    shop.show('wallet'); await flush();
    root.querySelector('#topup-amount').value = '2';
    root.querySelector('#topup-form button').click(); await flush();
    root.querySelector('[data-more-entries]').click();
    finish(); await flush();
    older(); await flush();
    root.querySelector('#topup-form button').click(); await flush();
    return [root.querySelectorAll('.bill').length, keys.length, new Set(keys).size];
  });
  assert.deepEqual(result, [51, 4, 1]);
});

test('late order history and bill filters keep a failed top-up visible until the next attempt', async () => {
  const result = await page.evaluate(async () => {
    const { createShop } = await import('/shop.js'), { api } = await import('/api.js');
    const flush = () => new Promise(resolve => setTimeout(resolve, 0));
    let finish;
    api.shop = async () => ({ products: [], canTopup: true, topupMin: 100, topupMax: 5000 });
    api.wallet = async () => ({ wallet: { cash: 0, bonus: 0 }, entries: [], topups: [] });
    api.orders = () => new Promise(resolve => { finish = () => resolve({ orders: [] }); });
    api.createTopup = async () => { throw Error('offline'); };
    window.open = () => null;
    const shop = createShop({ root, toast() {} });
    shop.show('wallet'); await flush();
    root.querySelector('#topup-amount').value = '2';
    root.querySelector('#topup-form button').click(); await flush();
    const error = () => root.querySelector('#topup-error:not([hidden])')?.textContent;
    const seen = [error()];
    finish(); await flush(); seen.push(error());
    root.querySelector('[data-bills=orders]').click(); seen.push(error());
    return seen;
  });
  assert.deepEqual(result, ['offline', 'offline', 'offline']);
});

test('a new payment opens in its own window even if a refresh meanwhile still shows the older one', async () => {
  const result = await page.evaluate(async () => {
    const { createShop } = await import('/shop.js'), { api } = await import('/api.js');
    const flush = async () => { for (let i = 0; i < 4; i++) await new Promise(resolve => setTimeout(resolve, 0)); };
    const make = no => ({ no, amount: 300, status: 'pending', createdAt: '2029-12-31', expiresAt: '2030-01-01' });
    const tab = { closed: false, url: '', close() { this.closed = true; }, location: { replace: url => { tab.url = url; } } };
    let topups = [make('old')], created;
    window.open = () => tab;
    api.shop = async () => ({ products: [], wallet: { cash: 0, bonus: 0 }, canTopup: true, topupMin: 100, topupMax: 5000 });
    api.orders = async () => ({ orders: [] });
    api.wallet = async () => ({ wallet: { cash: 0, bonus: 0 }, topups: [...topups], entries: [] });
    api.createTopup = () => new Promise(resolve => { created = resolve; });
    const shop = createShop({ root, toast() {}, now: () => 0 });
    shop.show('wallet'); await flush();
    root.querySelector('#topup-amount').value = '3';
    root.querySelector('#topup-form [type=submit]').click();
    shop.show('wallet'); await flush();
    topups = [make('new'), ...topups];
    created({ topup: make('new'), payUrl: '/pay/new' }); await flush();
    shop.reset();
    return [tab.closed, tab.url];
  });
  assert.deepEqual(result, [false, '/pay/new']);
});

test('a payment made while the wallet was left replaces the older one, before or after the reply', async () => {
  const result = await page.evaluate(async () => {
    const { createShop } = await import('/shop.js'), { api } = await import('/api.js');
    const wallet = { cash: 0, bonus: 0 };
    const make = no => ({ no, amount: 100, status: 'pending', createdAt: '2029-12-31', expiresAt: '2030-01-01' });
    let topups, created;
    api.shop = async () => ({ products: [], wallet, canTopup: true, topupMin: 100, topupMax: 50000 });
    api.orders = async () => ({ orders: [] });
    api.wallet = async () => ({ wallet, topups: [...topups], entries: [] });
    api.createTopup = () => new Promise(resolve => { created = resolve; });
    window.open = () => null;
    const flush = () => new Promise(resolve => setTimeout(resolve, 0));
    const seen = [];
    const shop = createShop({ root, toast() {}, now: () => 0 });
    for (const early of [true, false]) {
      topups = [make('old')];
      shop.show('wallet');
      await flush();
      root.querySelector('#topup-amount').value = '1';
      root.querySelector('#topup-form [type=submit]').click();
      shop.show('shop');
      await flush();
      if (early) { shop.show('wallet'); await flush(); }
      const topup = make('new');
      topups.unshift(topup);
      created({ topup, payUrl: '/pay/new' });
      await flush();
      if (!early) { shop.show('wallet'); await flush(); }
      await flush();
      seen.push(root.querySelector('#topup-status a').getAttribute('href'), root.querySelector('[data-check-topup]').dataset.checkTopup);
      shop.reset();
    }
    return seen;
  });
  assert.deepEqual(result, ['/pay/new', 'new', '/pay/new', 'new']);
});

test('the server alone decides which payment is offered, also after a lost reply', async () => {
  const result = await page.evaluate(async () => {
    const { createShop } = await import('/shop.js'), { api } = await import('/api.js');
    const wallet = { cash: 0, bonus: 0 };
    const make = (no, more) => ({ no, amount: 500, status: 'pending', createdAt: '2029-12-31', expiresAt: '2030-01-01', ...more });
    const product = (id, name) => ({ id, name, plan: 'plus', effect: 'exclusive', price: 500, days: 28, stock: 1 });
    let clock = 0, topups = [], create;
    const checked = [];
    api.shop = async () => ({ products: [product('a', 'A'), product('b', 'B')], wallet: { ...wallet }, canTopup: true, topupMin: 100, topupMax: 50000 });
    api.orders = async () => ({ orders: [] });
    api.wallet = async () => ({ wallet: { ...wallet }, topups: [...topups], entries: [] });
    api.createTopup = body => create(body);
    api.checkTopup = async no => { checked.push(no); return make(no); };
    window.open = () => null;
    const flush = async () => { for (let i = 0; i < 6; i++) await new Promise(resolve => setTimeout(resolve, 0)); };
    const shop = createShop({ root, modal: controller, toast() {}, now: () => clock, refresh() {}, go: (...args) => shop.show(...args),
      open: (title, bodyHTML, footHTML) => controller.open({ title, bodyHTML, footHTML }) });
    const offers = () => root.querySelector('#topup-status a')?.getAttribute('href') ?? 'none';
    const press = selector => { document.querySelector(selector).click(); return flush(); };
    const visit = async name => { shop.show(name); await flush(); };
    const make1 = async (no, more) => { const topup = make(no, more); topups.unshift(topup); return { topup, payUrl: '/pay/' + no }; };
    const lost = status => async () => { if (!status) topups.unshift(make('new')); throw Object.assign(Error('no answer'), { status: status || 0 }); };
    const buyA = async () => { shop.reset(); controller.forceClose(); topups = []; clock += 20000; create = () => make1('a', { purchase: { status: 'waiting', name: 'A' } });
      await visit('shop'); await press('[data-buy="a"]'); await press('[form="buy-form"]'); };
    const results = [];
    for (const [how, status] of [['refresh', 0], ['return', 0], ['refused', 409]]) {
      await buyA(); results.push(offers());
      await visit('shop'); await press('[data-buy="b"]'); await press('#buy-topup');
      create = lost(status); await press('#topup-form [type=submit]');
      if (how === 'return') await visit('orders');
      await visit('wallet'); results.push(offers());
      clock += 20000; await press('[data-check-topup]'); results.push(checked.at(-1));
    }
    // The same for a direct purchase whose window is closed without an answer.
    await buyA(); await visit('shop'); await press('[data-buy="b"]'); create = lost(0); await press('[form="buy-form"]');
    controller.forceClose(); await visit('wallet'); results.push(offers());
    shop.reset(); controller.forceClose();
    return results;
  });
  assert.deepEqual(result, ['/pay/a', '/pay/new', 'new', '/pay/a', '/pay/new', 'new', '/pay/a', '/pay/a', 'a', '/pay/new']);
});

test('a purchase that the server answers differently starts over from what it says', async () => {
  const result = await page.evaluate(async () => {
    const { createShop } = await import('/shop.js'), { api } = await import('/api.js');
    const product = { id: 'p', name: 'Plus', plan: 'plus', effect: 'exclusive', price: 500, days: 28, stock: 1 };
    let cash = 0, reads = 0, answers = [], topups = [];
    const sent = [], said = [], pages = [];
    const answer = async body => { sent.push(body); const next = answers.shift(); if (next instanceof Error) throw next; return next; };
    const no = (code, status = 409) => Object.assign(Error(code || 'lost'), { code, status });
    api.shop = async () => { reads++; return { products: [product], wallet: { cash, bonus: 0 }, canTopup: true, topupMin: 100, topupMax: 50000 }; };
    api.orders = async () => ({ orders: [] });
    api.wallet = async () => ({ wallet: { cash, bonus: 0 }, topups, entries: [] });
    api.createTopup = answer;
    api.placeOrder = answer;
    const opened = window.open;
    window.open = () => { const tab = { closed: false, close() { this.closed = true; }, location: { replace(url) { tab.url = url; } } }; pages.push(tab); return tab; };
    const flush = async () => { for (let i = 0; i < 6; i++) await new Promise(resolve => setTimeout(resolve, 0)); };
    let view;
    const shop = createShop({ root, modal: controller, toast: text => said.push(text), now: () => 0, refresh() {}, go: (name, ...rest) => { view = name; shop.show(name, ...rest); },
      open: (title, bodyHTML, footHTML) => controller.open({ title, bodyHTML, footHTML }) });
    const press = selector => { document.querySelector(selector).click(); return flush(); };
    const results = [];
    const begin = async (money, ...next) => { shop.reset(); controller.forceClose(); cash = money; answers = next; said.length = sent.length = pages.length = 0; view = '';
      shop.show('shop'); await flush(); await press('[data-buy]'); reads = 0; await press('[form="buy-form"][type=submit]'); };
    try {
      for (const money of [0, 900]) for (const code of ['payment_unclear', 'purchase_waiting', 'request_ended']) {
        await begin(money, no(code));
        results.push([!!controller.instanceId, reads, said.join(), pages.every(p => p.closed)].join(' '));
        // The next attempt is a new request.
        const before = sent[0].idem;
        answers = [no('other')];
        await press('[data-buy]'); await press('[form="buy-form"][type=submit]');
        results.push(sent[1].idem !== before);
      }
      // The same if the refusal is the answer to the check of a lost reply.
      for (const money of [0, 900]) {
        await begin(money, no('', 0), no('request_ended'));
        results.push(controller.phase);
        await controller.reconcile(); await flush();
        results.push([!!controller.instanceId, reads, said.join(), sent[0].idem === sent[1].idem].join(' '));
      }
      // The former price is still on screen while the page is read again.
      const read = api.shop;
      for (const lost of [false, true]) {
        let release;
        api.shop = () => sent.length ? new Promise(resolve => { release = () => resolve(read()); }) : read();
        await begin(0, ...lost ? [no('', 0), no('request_ended')] : [no('payment_unclear')]);
        if (lost) await controller.reconcile();
        await press('[data-buy]');
        results.push(!!controller.instanceId);
        cash = 900;
        release(); await flush();
        await press('[data-buy]');
        results.push(document.querySelector('[form="buy-form"]').textContent);
      }
      api.shop = read;
      // A late refusal must not close the next window.
      let refuse;
      await begin(0, no('', 0), new Promise((_, reject) => { refuse = reject; }));
      const checking = controller.reconcile();
      controller.forceClose();
      controller.open({ title: 'Another' });
      refuse(no('request_ended'));
      await checking;
      results.push(controller.phase, reads, said.length);
      // Any other refusal keeps the window.
      await begin(0, no('too_many_topups')); results.push(controller.phase, said.length);
      // An earlier payment turned out to be paid: nothing to pay any more.
      const paid = { no: 'old', amount: 500, status: 'paid', createdAt: '2029-12-31', expiresAt: '2030-01-01', purchase: { name: 'Plus', status: 'placed' } };
      await begin(0, { topup: paid, payUrl: '/pay/old' });
      results.push(view, said.join(), pages[0].closed, pages[0].url ?? 'no page');
      await begin(0, { topup: { ...paid, status: 'pending', purchase: { productId: 'p', name: 'Plus', status: 'waiting', price: 500 } }, payUrl: '/pay/new' });
      results.push(view, said.length, pages[0].url);
      // Another device replaced it while the provider was being asked.
      await begin(0, { topup: { ...paid, amount: 400, status: 'pending', purchase: { productId: 'p', name: 'Plus', status: 'waiting', price: 500 } }, payUrl: '/pay/other' });
      results.push(view, pages[0].closed, pages[0].url ?? 'no page');
      for (const q of [{ productId: 'other' }, { parentId: 'o' }, { price: 400 }]) {
        await begin(0, { topup: { ...paid, status: 'pending', purchase: { productId: 'p', name: 'Plus', status: 'waiting', price: 500, ...q } }, payUrl: '/pay/other' });
        if (!pages[0].closed || pages[0].url) results.push('opened another payment');
      }
      results.push(JSON.stringify(sent[0].buy.seen));
    } finally { window.open = opened; shop.reset(); controller.forceClose(); }
    return results;
  });
  const again = ['payment_unclear', 'purchase_waiting', 'request_ended'].flatMap(code => [`false 1 ${code} true`, true]);
  assert.deepEqual(result, [...again, ...again, 'uncertain', 'false 1 request_ended true', 'uncertain', 'false 1 request_ended true',
    false, '付款 ¥5.00', false, '付款 ¥5.00', 'ready', 0, 0, 'ready', 0, 'orders', '付款成功，已购买「Plus」', true, 'no page', 'wallet', 0, '/pay/new', 'wallet', true, 'no page',
    '{"after":"","version":0}']);
});

test('the second click of a double click never pays, however busy the page is, nor does a key held down', async () => {
  await page.evaluate(async () => {
    const { createModalController } = await import('/modal.js');
    document.querySelector('dialog').outerHTML = '<dialog class="modal"><h2 class="modal__title"></h2><div class="modal__body"></div><div class="modal__foot"></div></dialog>';
    const dialog = document.querySelector('dialog'), [title, body, foot] = dialog.children, modal = createModalController({ dialog, title, body, foot });
    window.paid = [];
    window.busy = 0;
    const launch = document.querySelector('#launch');
    launch.style.cssText = 'position:fixed;inset:0;width:100%;height:100%'; // the window opens under the pointer
    launch.onclick = () => {
      modal.open({ title: '确认购买', bodyHTML: '<form id="buy" data-pays></form>', footHTML: '<button class="btn" type="submit" form="buy" autofocus>付款</button>' });
      document.querySelector('#buy').onsubmit = (e) => { e.preventDefault(); paid.push(e.timeStamp); modal.close(); };
      for (const end = performance.now() + busy; performance.now() < end;);
    };
  });
  const cdp = await page.context().newCDPSession(page), wait = ms => new Promise(resolve => setTimeout(resolve, ms));
  const open = () => page.evaluate(() => document.querySelector('dialog').open), paid = () => page.evaluate(() => window.paid.length);
  const click = async (box) => { for (const type of ['mousePressed', 'mouseReleased']) cdp.send('Input.dispatchMouseEvent', { type, x: box.x + box.width / 2, y: box.y + box.height / 2, button: 'left', clickCount: 1 }); };
  // Where the button to pay will be.
  await page.evaluate(() => document.querySelector('#launch').click());
  await wait(600);
  const box = await page.locator('dialog button[type=submit]').boundingBox();
  await page.keyboard.press('Escape');
  await wait(400);
  for (const busy of [0, 900]) {
    await page.evaluate((ms) => { window.busy = ms; }, busy);
    await click(box); await wait(200); await click(box);
    await wait(busy + 300);
    assert.deepEqual([await open(), await paid()], [true, 0], `busy for ${busy} ms`);
    await page.keyboard.press('Escape');
    await wait(400);
  }
  // Enter opens it and stays down.
  await page.evaluate(() => { window.busy = 0; document.querySelector('#launch').focus(); });
  const key = { key: 'Enter', code: 'Enter', windowsVirtualKeyCode: 13, text: '\r' };
  await cdp.send('Input.dispatchKeyEvent', { type: 'keyDown', ...key });
  for (let i = 0; i < 12; i++) { await wait(80); await cdp.send('Input.dispatchKeyEvent', { type: 'keyDown', autoRepeat: true, ...key }); }
  await cdp.send('Input.dispatchKeyEvent', { type: 'keyUp', ...key });
  assert.deepEqual([await open(), await paid()], [true, 0], 'a key held down');
  // On purpose it works: with the key, with the pointer, and with a tool that
  // reads the screen, which clicks without either.
  await page.keyboard.press('Enter');
  assert.deepEqual([await open(), await paid()], [false, 1]);
  const again = async () => { await wait(400); await click(box); await wait(800); };
  await again(); await click(box); await wait(200);
  assert.deepEqual([await open(), await paid()], [false, 2]);
  await again();
  await page.evaluate(() => {
    const pay = document.querySelector('dialog button[type=submit]');
    pay.dispatchEvent(new PointerEvent('pointerdown', { bubbles: true })); // and let go elsewhere
    pay.click();
  });
  assert.deepEqual([await open(), await paid()], [false, 3]);
  // The space bar clicks when it is let go, also after a while.
  await again();
  const space = { key: ' ', code: 'Space', windowsVirtualKeyCode: 32, text: ' ' };
  await page.locator('dialog button[type=submit]').focus();
  await cdp.send('Input.dispatchKeyEvent', { type: 'keyDown', ...space });
  for (let i = 0; i < 4; i++) { await wait(60); await cdp.send('Input.dispatchKeyEvent', { type: 'keyDown', autoRepeat: true, ...space }); }
  await cdp.send('Input.dispatchKeyEvent', { type: 'keyUp', ...space });
  await wait(100);
  assert.deepEqual([await open(), await paid()], [false, 4]);
  // Another key does not make an early click a late one.
  await wait(400); await click(box); await wait(200);
  await page.mouse.move(box.x + 5, box.y + 5); await page.mouse.down();
  await wait(600); await page.keyboard.press('Shift'); await page.mouse.up(); await wait(100);
  assert.deepEqual([await open(), await paid()], [true, 4]);
  // Neither does Enter, pressed too early as well.
  await page.keyboard.press('Escape');
  await wait(400); await click(box); await wait(200);
  await page.mouse.move(box.x + 5, box.y + 5); await page.mouse.down();
  await wait(50); await page.keyboard.press('Enter'); await wait(600); await page.mouse.up(); await wait(100);
  assert.deepEqual([await open(), await paid()], [true, 4]);
});

test('payments follow the page as last read: remembered, refreshed, unreadable, settled or expired', async () => {
  const result = await page.evaluate(async () => {
    const { createShop } = await import('/shop.js'), { api } = await import('/api.js');
    const wallet = { cash: 0, bonus: 0 }, keys = [], checks = [], said = [];
    const make = (no, more) => ({ no, amount: 300, status: 'pending', createdAt: '2029-12-31', expiresAt: '2030-01-01', ...more });
    const product = { id: 'p', name: 'Plus', plan: 'plus', effect: 'exclusive', price: 500, days: 28, stock: 1 };
    let topups = [], gate, down = false, create, clock = 1e6;
    const read = async answer => { const data = structuredClone(answer()); if (gate) await gate; if (down) throw Error('offline'); return data; };
    const find = async no => structuredClone(topups.find(t => t.no === no));
    api.shop = () => read(() => ({ products: [product], wallet, canTopup: true, topupMin: 100, topupMax: 50000 }));
    api.orders = async () => ({ orders: [] });
    api.wallet = () => read(() => ({ wallet, topups, entries: [] }));
    api.createTopup = ({ idem }) => { keys.push(idem); return create(); };
    api.topup = find;
    api.checkTopup = no => { checks.push(no); return find(no); };
    window.open = () => null;
    const later = window.setTimeout, polls = [];
    window.setTimeout = (fn, ms, ...rest) => ms === 3000 ? polls.push(fn) : later(fn, ms, ...rest);
    const flush = async () => { for (let i = 0; i < 6; i++) await new Promise(resolve => later(resolve, 0)); };
    const shop = createShop({ root, modal: controller, toast: text => said.push(text), now: () => clock, refresh() {}, go: (...args) => shop.show(...args),
      open: (title, bodyHTML, footHTML) => controller.open({ title, bodyHTML, footHTML }) });
    const link = () => root.querySelector('#topup-status a')?.getAttribute('href') ?? 'none';
    const press = async selector => { root.querySelector(selector)?.click(); await flush(); };
    const visit = async name => { shop.show(name); await flush(); };
    const slowly = async run => { let open; gate = new Promise(resolve => { open = resolve; }); await run(); gate = null; open(); await flush(); };
    const topUp = async () => { root.querySelector('#topup-amount').value = '3'; await press('#topup-form [type=submit]'); };
    const answer = no => async () => { if (!topups.some(t => t.no === no)) topups = [make(no), ...topups]; return { topup: make(no), payUrl: '/pay/' + no }; };
    const results = [];
    try {
      // Remembered: no link, nothing is sent and no purchase opens.
      topups = [make('old')]; await visit('wallet'); results.push(link()); await visit('shop');
      create = answer('early');
      await slowly(async () => { await visit('wallet'); results.push(link(), !!root.querySelector('.lead__sum')); await topUp(); });
      await slowly(async () => { await visit('shop'); await press('[data-buy]'); });
      results.push(keys.length, !!controller.instanceId);
      // Refreshed: the reply that comes late is about the payment that opens now.
      await visit('wallet'); let reply; create = () => new Promise(resolve => { reply = no => resolve({ topup: make(no), payUrl: '' }); });
      await topUp(); topups = [make('newer'), make('slow'), ...topups]; await visit('wallet'); results.push(link());
      reply('slow'); await flush(); results.push(link());
      // Settled: the same amount is a new request.
      topups = []; await visit('wallet'); create = async () => { topups = [make('lost')]; throw Error('timeout'); };
      await topUp(); await visit('wallet'); results.push(link());
      topups[0].status = 'paid'; await press('[data-check-topup]'); create = answer('again'); await topUp();
      results.push(link(), keys.at(-1) !== keys.at(-2));
      // Unreadable: nothing is checked while nothing is offered. Expired after trying again: the link goes.
      down = true; await visit('wallet'); clock += 60000; checks.length = 0; shop.back(); await flush(); results.push(link(), checks.length);
      down = false; await press('[data-reload]'); results.push(link(), checks.join());
      topups[0].status = 'expired'; await polls.at(-1)(); results.push(link(), root.querySelector('#topup-status').textContent.slice(0, 7));
      // The button asks even right after an automatic check.
      topups = [make('last')]; await visit('orders'); await visit('wallet'); checks.length = 0; shop.back(); await flush();
      topups[0].status = 'paid'; said.length = 0; await press('[data-check-topup]'); results.push(checks.length, said.join());
    } finally { window.setTimeout = later; shop.reset(); }
    return results;
  });
  assert.deepEqual(result, ['/pay/old', 'none', true, 0, false, '/pay/newer', '/pay/slow', '/pay/lost', '/pay/again', true,
    'none', 0, '/pay/again', 'again', 'none', '这笔充值已超时', 2, '充值 ¥3.00 已到账']);
});

test('the payment for the product that was chosen last is offered, and a lost reply does not fall back to an older one', async () => {
  const result = await page.evaluate(async () => {
    const { createShop } = await import('/shop.js'), { api } = await import('/api.js');
    const wallet = { cash: 0, bonus: 0 }, keys = [];
    const make = (no, id, more) => ({ no, amount: 500, status: 'pending', createdAt: '2029-12-31', expiresAt: '2030-01-01', ...id && { purchase: { status: 'waiting', name: id.toUpperCase(), productId: id, price: 500 } }, ...more });
    const product = id => ({ id, name: id.toUpperCase(), plan: 'plus', effect: 'exclusive', price: 500, days: 28, stock: 1 });
    let topups = [], create;
    api.shop = async () => ({ products: [product('a'), product('b')], wallet: { ...wallet }, canTopup: true, topupMin: 100, topupMax: 50000 });
    api.orders = async () => ({ orders: [] });
    api.wallet = async () => ({ wallet: { ...wallet }, topups: structuredClone(topups), entries: [] });
    api.createTopup = async body => { keys.push(body.idem); return create(body); };
    window.open = () => null;
    const flush = async () => { for (let i = 0; i < 6; i++) await new Promise(resolve => setTimeout(resolve, 0)); };
    const start = () => { const shop = createShop({ root, modal: controller, toast() {}, now: () => 0, refresh() {}, go: (...args) => shop.show(...args),
      open: (title, bodyHTML, footHTML) => controller.open({ title, bodyHTML, footHTML }) }); return shop; };
    let shop = start();
    const offers = () => root.querySelector('#topup-status a')?.getAttribute('href') ?? 'none';
    const press = selector => { document.querySelector(selector).click(); return flush(); };
    const visit = async name => { shop.show(name); await flush(); };
    const results = [];
    // The server returns the payment that is open for a product.
    create = async ({ buy }) => { const id = buy.productId; let t = topups.find(x => x.no === id); if (!t) topups.unshift(t = make(id, id)); return { topup: t, payUrl: '/pay/' + id }; };
    for (const id of ['a', 'b', 'a']) {
      await visit('shop'); await press(`[data-buy="${id}"]`);
      if (id === 'a' && !results.length) results.push(document.querySelector('.shop-what').textContent);
      await press('[form="buy-form"]'); results.push(offers());
    }
    await visit('wallet'); results.push(offers());
    shop.hide(); shop = start(); // the page was loaded again
    await visit('wallet'); results.push(offers());
    // A top-up is made, but nobody hears of it.
    let lost = true;
    create = async () => { if (!topups.some(t => t.no === 'new')) topups.unshift(make('new')); if (lost) { lost = false; throw Object.assign(Error('timeout'), { status: 0 }); } return { topup: make('new'), payUrl: '/pay/new' }; };
    keys.length = 0;
    root.querySelector('#topup-amount').value = '5';
    await press('#topup-form [type=submit]'); results.push(offers(), keys.length, new Set(keys).size);
    // A clear refusal is not repeated, and the page keeps what is open.
    create = async () => { throw Object.assign(Error('no'), { status: 409 }); };
    root.querySelector('#topup-amount').value = '6';
    await press('#topup-form [type=submit]'); results.push(keys.length, root.querySelector('#topup-error').textContent);
    // Nor does it forget which one that is, when the page is read again.
    topups.unshift(make('late')); shop.hide(); shop = start(); await visit('wallet'); results.push(offers());
    // Neither does a purchase that was refused.
    await visit('shop'); await press('[data-buy="b"]'); create = async () => { throw Object.assign(Error('no'), { status: 409, code: 'price_changed' }); };
    await press('[form="buy-form"]'); controller.forceClose(); await visit('wallet'); results.push(offers());
    // What was paid for a product while another one is watched still leads back to it.
    wallet.cash = 0; topups = [make('b', 'b')]; await visit('shop'); await press('[data-buy="a"]'); await press('#buy-topup');
    create = async () => { topups.unshift(make('own')); return { topup: make('own'), payUrl: '/pay/own' }; };
    await press('#topup-form [type=submit]'); results.push(offers());
    topups = [make('later', 'b'), make('own', '', { status: 'paid' }), topups[1]]; wallet.cash = 500;
    root.dataset.view = ''; await visit('wallet');
    results.push(root.dataset.view, document.querySelector('.shop-what')?.textContent);
    controller.forceClose(); shop.reset();
    return results;
  });
  assert.deepEqual(result, ['APlus · 28 天', '/pay/a', '/pay/b', '/pay/a', '/pay/a', '/pay/a', '/pay/new', 2, 1, 3, 'no', '/pay/new', '/pay/new', '/pay/own', 'shop', 'APlus · 28 天']);
});

test('a refresh cannot retarget a focused action or drop the action next to a busy button', async () => {
  assert.deepEqual(await page.evaluate(async () => {
    const { morph } = await import('/motion.js'), { setBusy } = await import('/format.js');
    const button = action => '<button data-' + action + '="id">' + action + '</button>';
    morph(root, ['refresh', 'usage', 'probe'].map(button).join(''));
    const busy = root.querySelector('[data-usage]');
    root.querySelector('[data-probe]').focus();
    setBusy(busy, true, '处理中');
    morph(root, ['reauth', 'refresh', 'usage', 'probe'].map(button).join(''));
    return [!!root.querySelector('[data-refresh]'), root.querySelectorAll('[data-usage]').length,
      document.activeElement.dataset.probe];
  }), [true, 1, 'id']);
});

test('a refund result whose answer got lost stays open until the payments were read again', async () => {
  const result = await page.evaluate(async () => {
    const { createShopAdmin } = await import('/admin/shop.js'), { api } = await import('/api.js');
    const pay = (no, tenantName) => ({ no, tenantName, amount: 5200, status: 'refunding', createdAt: '2026-12-23T10:00:00Z' });
    let down = false;
    const said = [], sent = [], lost = Object.assign(Error('offline'), { status: 0 });
    api.shopAdmin = async () => { if (down) throw lost; return { topups: [pay('a', '甲'), pay('b', '乙')] }; };
    api.shopChange = async (...args) => { sent.push(args); down = true; throw lost; };
    const admin = createShopAdmin({ workspace: () => root, toast: text => said.push(text), snapshot: () => ({}), dialogs: controller,
      openModal: (title, bodyHTML, footHTML) => controller.open({ title, bodyHTML, footHTML }) });
    const flush = async () => { for (let i = 0; i < 4; i++) await new Promise(resolve => setTimeout(resolve, 0)); };
    const dialog = document.querySelector('dialog'), check = () => { [...dialog.querySelectorAll('button')].find(b => b.textContent === '刷新核对').click(); return flush(); };
    admin.open('topups'); admin.show(); await flush();
    const offered = root.querySelectorAll('[data-refund-topup]').length;
    root.querySelector('[data-refund-result=b]').click();
    const named = /乙/.test(dialog.textContent) && !/甲/.test(dialog.textContent);
    document.querySelector('[name=r-done][value="0"]').checked = true;
    document.querySelector('#shop-edit').requestSubmit(); await flush();
    const states = [dialog.open]; await check(); states.push(dialog.open);
    down = false; await check(); states.push(dialog.open);
    return [offered, named, sent.map(x => x[1]), states, said.at(-1)];
  });
  assert.deepEqual(result, [0, true, ['/topups/b/refund-result'], [true, true, false], '列表已更新，请核对后再决定是否重试']);
});

test('codes for clients are off until they are switched on, and only offered beside a client shop that is open', async () => {
  const result = await page.evaluate(async () => {
    const { createShopAdmin } = await import('/admin/shop.js'), { api } = await import('/api.js');
    const settings = { paused: false, rebateBp: 1000, rebateDays: 7, topupMin: 100, topupMax: 200000, autoReissue: false, autoReissueDaily: 5, clientShop: 0 };
    const sent = [], results = [];
    api.shopAdmin = async () => ({ settings, canTopup: true, products: [], overview: {} });
    api.shopChange = async (method, path, body) => { sent.push(body.clientCodes); Object.assign(settings, body); };
    const admin = createShopAdmin({ workspace: () => root, toast() {}, snapshot: () => ({}), dialogs: controller, openModal() {} });
    const flush = async () => { for (let i = 0; i < 4; i++) await new Promise(resolve => setTimeout(resolve, 0)); };
    const save = () => { root.querySelector('#shop-settings').requestSubmit(); return flush(); };
    const look = () => results.push([root.querySelector('[data-codes]').offsetParent !== null, root.querySelector('#set-codes').value]);
    admin.open('settings'); admin.show(); await flush(); look();
    await save();
    root.querySelector('#set-client').value = '1'; root.querySelector('#set-client').dispatchEvent(new Event('change')); look();
    root.querySelector('#set-codes').value = '1'; await save(); look();
    return [results, sent];
  });
  assert.deepEqual(result, [[[false, ''], [true, ''], [true, '1']], [false, true]]);
});

test('a verified balance adjustment waits for the new list without sending another adjustment', async () => {
  const result = await page.evaluate(async () => {
    const { createShopAdmin } = await import('/admin/shop.js'), { api } = await import('/api.js');
    const lost = Object.assign(Error('offline'), { status: 0 }), keys = [];
    let down = false, cash = 100;
    api.shopAdmin = async () => {
      if (down) throw lost;
      return { users: [{ id: 'u', name: '甲', cash, bonus: 0 }], groups: [] };
    };
    api.shopChange = async (_, path, body) => {
      keys.push(body.idem);
      if (keys.length === 1) throw lost;
      cash = 300;
      return { cash, bonus: 0 };
    };
    const admin = createShopAdmin({ workspace: () => root, dialogs: controller, toast() {},
      openModal: (title, bodyHTML, footHTML) => controller.open({ title, bodyHTML, footHTML }) });
    const flush = () => new Promise(resolve => setTimeout(resolve, 0));
    admin.open('users'); admin.show(); await flush();
    root.querySelector('[data-adjust]').click();
    document.querySelector('#a-cash').value = '2';
    document.querySelector('#a-reason').value = '补款';
    document.querySelector('#shop-edit').requestSubmit(); await flush();
    down = true; await controller.reconcile();
    const held = !!controller.instanceId;
    down = false; await controller.reconcile();
    return [held, !!controller.instanceId, keys.length, keys[0] === keys[1], root.querySelector('tbody .num').textContent];
  });
  assert.deepEqual(result, [true, false, 2, true, '¥3.00']);
});

test('checking an overview refund requires fresh orders even when a missing endpoint is silent', async () => {
  const result = await page.evaluate(async () => {
    const { createOverview } = await import('/admin/overview.js'), { createShopAdmin } = await import('/admin/shop.js'), { api } = await import('/api.js');
    const order = { id: 'o', name: 'Plus', status: 'active', effect: 'exclusive', help: '待处理', cash: 200, bonus: 0 };
    let missing = false, done = false;
    api.shopAdmin = async path => {
      if (path === '/orders/o') return { events: [] };
      if (path.includes('status=active') && missing) throw Object.assign(Error('missing'), { status: 404 });
      return { orders: path.includes('status=active') && !done ? [order] : [], topups: [] };
    };
    api.alerts = api.listSwapRequests = api.errorLogs = async () => ({});
    api.shopChange = async () => { throw Object.assign(Error('offline'), { status: 0 }); };
    const ui = { workspace: () => root, snapshot: () => ({}), clock: Date, onCount() {}, onTitle() {} };
    const overview = createOverview(ui);
    const admin = createShopAdmin({ ...ui, dialogs: controller, toast() {}, changed: overview.reload,
      openModal: (title, bodyHTML, footHTML) => controller.open({ title, bodyHTML, footHTML }) });
    const flush = () => new Promise(resolve => setTimeout(resolve, 0));
    overview.render(true); await flush();
    admin.order(overview.order('o')); await flush();
    document.querySelector('[data-order-action=refund]').click();
    document.querySelector('#shop-edit').requestSubmit(); await flush();
    missing = true;
    await controller.reconcile();
    const states = [!!controller.instanceId, !!overview.order('o')];
    missing = false; done = true;
    await controller.reconcile();
    return [...states, !!controller.instanceId, !!overview.order('o')];
  });
  assert.deepEqual(result, [true, true, false, false]);
});

test('choosing an account keeps the focus on its row', async () => {
  assert.equal(await page.evaluate(async () => {
    const { morph } = await import('/motion.js'), { accountList } = await import('/admin/accounts.js');
    const items = ['a', 'b'].map(id => ({ key: id, id, email: id + '@example.test', plan: 'Plus', windows: [], term: '' }));
    morph(root, accountList(items, 'a'));
    const second = root.querySelector('[data-account-open=b]');
    second.focus();
    morph(root, accountList(items, 'b'));
    return second === document.activeElement && second.getAttribute('aria-pressed');
  }), 'true');
});

test('reloading releases and budgets keeps each action attached to its original row', async () => {
  assert.deepEqual(await page.evaluate(async () => {
    const { morph } = await import('/motion.js');
    const { clientUpdatesHTML } = await import('/admin/client-updates.js');
    const { renderBudget } = await import('/budgets.js');
    const releases = builds => clientUpdatesHTML({ insiders: 1, policy: { all: 0, test: 0 }, devices: [], counts: {},
      releases: builds.map(build => ({ build, platforms: ['darwin-arm64'] })) });
    const budgets = ids => ids.map(id => renderBudget({ id, mode: 'tokens', remaining: 1 }, { edit: true })).join('');
    return [ [releases, '[data-build]'], [budgets, '[data-budget-edit]'] ].map(([draw, selector]) => {
      morph(root, draw([1]));
      const first = root.querySelector(selector);
      first.focus();
      morph(root, draw([2, 1]));
      return document.activeElement === root.querySelectorAll(selector)[1] && first === document.activeElement;
    });
  }), [true, true]);
});

test('adding a selected option applies the new device choice without resetting other drafts', async () => {
  const result = await page.evaluate(async () => {
    const { morph } = await import('/motion.js');
    const html = more => '<input><select><option value="a">A</option>' + more + '</select>';
    morph(root, html('<option selected value="previous">Previous</option>'));
    root.querySelector('input').value = 'draft';
    morph(root, html('<option value="previous">Previous</option><option selected value="b">B</option>'));
    return [root.querySelector('select').value, root.querySelector('input').value];
  });
  assert.deepEqual(result, ['b', 'draft']);
});

test('an interrupted resize cannot disable scrolling in the next dialog', async () => {
  await page.evaluate(() => controller.open({ title: '短', bodyHTML: '<p>短</p>' }));
  await page.waitForFunction(() => !!document.querySelector('dialog[open]')?.offsetHeight);
  await page.waitForTimeout(100);
  await page.evaluate(() => controller.open({ title: '长', bodyHTML: '<p>长</p>'.repeat(60) }));
  await page.waitForSelector('dialog[data-fluid]', { timeout: 2000 });
  await page.evaluate(() => controller.close());
  await page.waitForTimeout(350);
  await page.evaluate(() => controller.open({ title: '再开', bodyHTML: '<p>长</p>'.repeat(60) }));
  assert.equal(await page.locator('.modal__body').evaluate(el => getComputedStyle(el).overflowY), 'auto');
});

test('copy feedback expiring after a redraw leaves the button labelled', async () => {
  const label = await page.evaluate(async () => {
    const { morph } = await import('/motion.js'), { copyFrom } = await import('/format.js');
    Object.defineProperty(navigator, 'clipboard', { value: { writeText: async () => {} } });
    const html = '<button class="btn" data-copy="example">复制</button>';
    morph(root, html);
    let expire;
    window.setTimeout = fn => { expire = fn; };
    await copyFrom(root.firstChild, 'example');
    morph(root, html);
    expire();
    return root.textContent;
  });
  assert.equal(label, '复制');
});

test('failed shop filters cannot mix the old rows with a different query', async () => {
  const state = await page.evaluate(async () => {
    const { createShopAdmin } = await import('/admin/shop.js'), { api } = await import('/api.js');
    const flush = () => new Promise(resolve => setTimeout(resolve, 0));
    let fail;
    api.shopAdmin = async path => {
      if (path.includes('status=queued') || path.includes('attention=1')) return new Promise((_, reject) => { fail = reject; });
      if (path.startsWith('/orders')) return { orders: [{ id: 'original', name: '订单', status: 'active', cash: 100, bonus: 0 }], next: 7 };
      if (path.startsWith('/topups')) return { topups: [{ no: 'original', amount: 100, status: 'paid' }] };
      return { products: [] };
    };
    const admin = createShopAdmin({ workspace: () => root, toast() {}, snapshot: () => ({}) });
    admin.open('orders');
    admin.show();
    await flush();
    const result = [];
    for (const tab of ['orders', 'topups']) {
      if (tab === 'topups') { admin.open(tab); await flush(); }
      const filter = root.querySelector('#order-filter, #topup-attention');
      if (tab === 'orders') filter.value = 'queued'; else filter.checked = true;
      filter.dispatchEvent(new Event('change'));
      result.push(!!root.querySelector('tbody').closest('[inert]'));
      fail(Error('offline'));
      await flush();
      result.push(tab === 'orders' ? filter.value : filter.checked);
    }
    return result;
  });
  assert.deepEqual(state, [true, '', true, false]);
});

test('an immediate reversal or reduced motion supersedes earlier progress frames', async () => {
  await page.evaluate(async () => {
    const { slide } = await import('/motion.js');
    root.innerHTML = '<progress max="100" value="10"></progress><progress max="100" value="30"></progress>';
    const [a, b] = root.children;
    slide(a, 10, 80);
    slide(a, 10, 10);
    slide(b, 30, 90);
  });
  await page.emulateMedia({ reducedMotion: 'reduce' });
  await page.evaluate(async () => {
    const { slide } = await import('/motion.js');
    slide(root.lastChild, root.lastChild.value, 5);
  });
  await page.waitForTimeout(400);
  assert.deepEqual(await page.evaluate(() => [...root.children].map(el => el.value)), [10, 5]);
});

test('a browser without pseudo-element animations keeps the real navigation button still', async () => {
  const animated = await page.evaluate(async () => {
    delete KeyframeEffect.prototype.pseudoElement;
    const animate = Element.prototype.animate;
    Element.prototype.animate = function (frames, options) {
      const { pseudoElement, ...supported } = options;
      return animate.call(this, frames, supported);
    };
    root.innerHTML = '<div class="segmented"><button class="segmented__item is-active">一</button><button class="segmented__item">二</button></div>';
    await Promise.resolve();
    const [a, b] = root.querySelectorAll('button');
    a.classList.remove('is-active');
    b.classList.add('is-active');
    await Promise.resolve();
    return b.getAnimations().some(animation => animation.effect.getKeyframes().some(frame => frame.width));
  });
  assert.equal(animated, false);
});

test('inserting a long list does not force layout for every row', async () => {
  const reads = await page.evaluate(async () => {
    const { morph } = await import('/motion.js');
    const height = Object.getOwnPropertyDescriptor(HTMLElement.prototype, 'offsetHeight').get;
    let reads = 0;
    Object.defineProperty(HTMLElement.prototype, 'offsetHeight', { get() { reads++; return height.call(this); } });
    root.innerHTML = '<table><tbody><tr data-key="0"><td>0</td></tr></tbody></table>';
    morph(root, '<table><tbody>' + Array.from({ length: 300 }, (_, i) => '<tr data-key="' + i + '"><td>' + i + '</td></tr>').join('') + '</tbody></table>');
    return reads;
  });
  assert.ok(reads < 10, String(reads));
});

test('the portal respects reduced motion when navigating to a narrow wallet', async () => {
  await page.emulateMedia({ reducedMotion: 'reduce', colorScheme: 'dark' });
  await page.setViewportSize({ width: 320, height: 650 });
  await page.route('https://motion.test/portal', async route => route.fulfill({
    contentType: 'text/html', body: await readFile(new URL('../index.html', import.meta.url)),
  }));
  const wallet = { cash: 10000, bonus: 0 };
  await page.route('https://motion.test/api/**', route => {
    const path = new URL(route.request().url()).pathname;
    const json = path === '/api/state' ? { role: 'tenant', tenantId: 'example', serverTime: new Date().toISOString(),
      tenants: [{ id: 'example', name: '用户', userKind: 'exclusive' }], devices: [], grants: [], accounts: [], exclusiveAccounts: [] }
      : { orders: [], topups: [], entries: [], wallet, products: [], summary: {}, daily: [], breakdown: [], canTopup: true, topupMin: 100, topupMax: 200000 };
    return route.fulfill({ json });
  });
  await page.goto('https://motion.test/portal');
  await page.waitForSelector('#portal-nav', { timeout: 2500 });
  await page.evaluate(() => {
    const nav = document.querySelector('#portal-nav');
    nav.scrollTo = ({ behavior }) => { window.behavior = behavior; };
  });
  await page.locator('button[data-view="wallet"]').click({ timeout: 2500 });
  await page.waitForSelector('#topup-form', { timeout: 2500 });
  assert.equal(await page.evaluate(() => window.behavior), 'auto');
  assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth));
});

test('a client release response after a session reset cannot unlock or repaint the next session', async () => {
  const state = await page.evaluate(async () => {
    const { createClientUpdates } = await import('/admin/client-updates.js'), { api } = await import('/api.js');
    const flush = () => new Promise(resolve => setTimeout(resolve, 0));
    const data = build => ({ insiders: 1, policy: { all: 0, test: 0 }, devices: [], counts: {}, releases: [{ build, platforms: ['darwin-arm64'] }] });
    let finish, locked;
    api.clientUpdates = async () => data(2);
    api.pushClientUpdate = () => new Promise(resolve => { finish = resolve; });
    const updates = createClientUpdates({ workspace: root, setModalLocked: value => { locked = value; }, toast() {},
      openModal: (title, bodyHTML, footHTML) => controller.open({ title, bodyHTML, footHTML }), closeModal: controller.close });
    updates.show();
    await flush();
    root.querySelector('[data-build]').click();
    document.querySelector('#client-update-ok').click();
    updates.close();
    controller.forceClose();
    root.replaceChildren();
    api.clientUpdates = async () => data(3);
    updates.show();
    await flush();
    controller.open({ title: '新的操作' });
    locked = true;
    finish(data(2));
    await flush();
    return [locked, root.querySelector('[data-build]').dataset.build];
  });
  assert.deepEqual(state, [true, '3']);
});

test('a same-title step keeps footer focus but lets a new field take over from the heading', async () => {
  assert.deepEqual(await page.evaluate(() => {
    const step = { title: '同一流程', bodyHTML: '<input id="field" autofocus>', footHTML: '<button id="next">继续</button>' };
    controller.open({ title: step.title });
    controller.open(step);
    const field = document.activeElement.id;
    document.querySelector('#next').focus();
    controller.open(step);
    return [field, document.activeElement.id];
  }), ['field', 'next']);
});

test('the exit picture has no private text, field values, links or form associations', async () => {
  assert.deepEqual(await page.evaluate(() => {
    controller.open({ title: '测试', bodyHTML: `<form id="example">
      <div data-sensitive id="temp-password">sample</div>
      <textarea data-sensitive id="imp-payload">sample</textarea>
      <input data-sensitive value="sample"><input type="password" value="sample">
      <a href="/sample">打开</a><input id="label" value="普通备注"></form>`,
      footHTML: '<button data-action="save" form="example">保存</button>' });
    document.querySelector('#imp-payload').value = 'sample draft';
    controller.close();
    const copy = document.querySelector('.is-leaving');
    return [copy.inert, copy.getAttribute('aria-hidden'), copy.outerHTML.includes('sample'),
      !!copy.querySelector('form, [id], [form], [data-action], a[href]'),
      [...copy.querySelectorAll('textarea,input')].map(el => el.value)];
  }), [true, 'true', false, false, ['', '', '', '普通备注']]);
});

test('a cancelled exit, reopening and session resets retire both layers together', async () => {
  const counts = await page.evaluate(() => {
    window.layers = () => [...document.querySelectorAll('.modal-shade, .is-leaving')];
    const result = [];
    for (let i = 0; i < 4; i++) {
      controller.open({ title: '测试' });
      result.push(layers().length);
      controller.close();
      result.push(layers().length);
    }
    controller.forceClose();
    result.push(layers().length);
    controller.open({ title: '测试' });
    controller.close();
    for (const el of layers()) for (const run of el.getAnimations()) run.cancel();
    return result;
  });
  await page.waitForTimeout(400);
  assert.deepEqual([counts, await page.evaluate(() => layers().length)], [[0, 2, 0, 2, 0, 2, 0, 2, 0], 0]);
});

test('a stalled exit is discarded even without a finish event', async () => {
  await page.evaluate(() => {
    controller.open({ title: '测试' });
    controller.close();
    for (const el of document.querySelectorAll('.modal-shade, .is-leaving')) {
      for (const run of el.getAnimations()) run.pause();
    }
  });
  await page.waitForTimeout(400);
  assert.equal(await page.locator('.modal-shade, .is-leaving').count(), 0);
});

async function setupToasts() {
  await page.evaluate(async () => {
    const { createToaster } = await import('/format.js');
    window.region = document.createElement('div');
    region.className = 'toast-region';
    region.setAttribute('aria-live', 'polite');
    document.body.append(region);
    window.toast = createToaster(region);
  });
}

test('a new toast measures the full stack, resets the lift and lets clicks through', async () => {
  await setupToasts();
  const result = await page.evaluate(() => {
    root.innerHTML = '<button style="position:fixed;inset:auto 0 0;height:80px">继续</button>' +
      '<button style="position:fixed;inset:0 0 auto;height:80px">返回</button>';
    toast('已保存');
    const raised = region.getBoundingClientRect().bottom <= innerHeight - 80;
    root.replaceChildren();
    toast('已刷新');
    const box = region.getBoundingClientRect();
    return [raised, region.style.getPropertyValue('--lift'), region.dataset.place,
      document.elementFromPoint(box.x + 10, box.y + 10).closest('.toast-region') === null];
  });
  assert.deepEqual(result, [true, '0px', 'bottom', true]);
});

test('a repeated toast avoids the front dialog instead of the one below it', async () => {
  await page.emulateMedia({ reducedMotion: 'reduce' });
  await setupToasts();
  assert.equal(await page.evaluate(async () => {
    const { createVerifier } = await import('/session.js');
    controller.open({ title: '设置' });
    toast('请重试');
    createVerifier(() => true)();
    const front = document.activeElement.closest('dialog');
    front.style.cssText = 'margin:auto auto 0;max-height:none';
    const foot = front.querySelector('.modal__foot');
    foot.innerHTML = '<button class="btn" style="width:100%">继续</button>';
    toast('请重试');
    const box = region.getBoundingClientRect();
    return box.height > 0 && box.bottom < foot.querySelector('button').getBoundingClientRect().top;
  }), true);
});

test('status and alert messages are accessible inside the active modal without moving focus', async () => {
  await setupToasts();
  await page.evaluate(() => {
    controller.open({ title: '设置', bodyHTML: '<input autofocus id="draft">' });
    toast('已保存', 'success');
    toast('请重试', 'error');
  });
  const dialog = page.locator('dialog[open]');
  assert.equal(await dialog.getByRole('status').filter({ hasText: '已保存' }).count(), 1);
  assert.equal(await dialog.getByRole('alert').filter({ hasText: '请重试' }).count(), 1);
  assert.equal(await page.evaluate(() => document.activeElement.id), 'draft');
  if (browser.browserType().name() === 'chromium') {
    const session = await page.context().newCDPSession(page);
    const { nodes } = await session.send('Accessibility.getFullAXTree');
    const spoken = nodes.filter(n => !n.ignored && n.role.value === 'StaticText').map(n => n.name.value);
    assert.deepEqual(spoken.filter(text => ['已保存', '请重试'].includes(text)), ['已保存', '请重试']);
  }
  await page.evaluate(async () => {
    const { createVerifier } = await import('/session.js');
    createVerifier(() => true)();
    toast('请重试', 'error');
  });
  assert.equal(await dialog.last().getByRole('alert').filter({ hasText: '请重试' }).count(), 1);
  await page.evaluate(() => {
    document.querySelector('[data-cancel]').click();
    controller.close();
    controller.open({ title: '新窗口' });
  });
  assert.doesNotMatch(await dialog.innerText(), /已保存|请重试/);
});

test('a renewal opens once, survives a failed read and cannot fall back to another account after a top-up', async () => {
  const result = await page.evaluate(async () => {
    const { createShop } = await import('/shop.js'), { api } = await import('/api.js');
    const wallet = { cash: 0, bonus: 0 };
    const product = { id: 'p', name: '续费', plan: 'plus', effect: 'exclusive_renew', price: 200, days: 28 };
    const data = { products: [product], wallet, canTopup: true, topupMin: 100, topupMax: 1000 };
    const order = { id: 'a', plan: 'plus', effect: 'exclusive', status: 'active', endsAt: '2030-01-02' };
    const other = { ...order, id: 'b', endsAt: '2030-01-01' };
    const topup = { no: 'payment', amount: 200, status: 'pending', expiresAt: '2030-01-01' };
    let read = async () => data, payments = 0;
    api.shop = () => read();
    api.orders = async () => ({ orders: [other, order] });
    api.wallet = async () => ({ wallet, entries: [], topups: [] });
    api.createTopup = async () => { payments++; return { topup }; };
    api.checkTopup = async () => ({ ...topup, status: 'paid' });
    window.open = () => null;
    const flush = () => new Promise(resolve => setTimeout(resolve, 0));
    const shop = createShop({ root, modal: controller, toast() {}, now: Date.now, go: (...args) => shop.show(...args),
      open: (title, bodyHTML, footHTML) => controller.open({ title, bodyHTML, footHTML }) });
    const results = [];
    const record = () => {
      results.push(document.querySelector('#buy-parent')?.value || '-');
      controller.close();
    };
    for (const stop of ['hide', 'reset', 'orders', 'failure', 'pause', 'delist']) {
      read = async () => {
        if (stop === 'failure') throw Error('offline');
        return { ...data, paused: stop === 'pause', products: stop === 'delist' ? [] : data.products };
      };
      shop.renew(order);
      if (stop === 'orders') shop.show('orders');
      if (stop === 'hide' || stop === 'reset') shop[stop]();
      await flush();
      read = async () => data;
      shop.show('shop');
      await flush();
      record();
    }
    shop.renew(order);
    await flush();
    results.push(document.querySelector('#buy-parent').value, payments);
    document.querySelector('#buy-topup').click();
    await flush();
    root.querySelector('#topup-form button').click();
    await flush();
    order.renewalId = 'already-renewed';
    wallet.cash = 200;
    shop.back();
    await flush();
    record();
    shop.reset();
    return [...results, payments];
  });
  assert.deepEqual(result, ['-', '-', '-', 'a', '-', '-', 'a', 0, '-', 1]);
});

// Run the real portal on the same offline routes as the component tests.
async function openPortal(state, hash = '', orders = [], more = {}) {
  page.setDefaultTimeout(4000);
  const requests = [];
  await page.route('https://motion.test/index.html', route => route.fulfill({ path: new URL('../index.html', import.meta.url).pathname }));
  await page.route('https://motion.test/api/**', route => {
    const req = route.request(), path = new URL(req.url()).pathname;
    requests.push([req.url(), req.postData()]);
    if (path === '/api/state') {
      if (!state) return route.fulfill({ status: 401, json: {} });
      return route.fulfill({ json: { ...state, serverTime: new Date().toISOString() } });
    }
    const data = { '/api/usage/devices': { devices: [] }, '/api/usage/report': { by: 'device', summary: {}, breakdown: [], daily: [] },
      '/api/shop/orders': { orders }, '/api/auth/logout': {}, ...more };
    return route.fulfill({ json: data[path] || {} });
  });
  await page.goto('https://motion.test/index.html' + hash);
  await page.locator(state ? '#portal-app' : '#portal-login').waitFor();
  return requests;
}

const customer = () => ({ role: 'tenant', tenantId: 't', tenants: [{ id: 't', name: '测试', userKind: 'exclusive' }],
  devices: [], grants: [], accounts: [] });

test('an invitation opened while signed in is discarded even on the same page', async () => {
  const requests = await openPortal(customer(), '#invite=FIRST');
  await page.evaluate(() => { location.hash = 'invite=SECOND'; });
  await page.waitForFunction(() => !location.hash);
  await page.locator('#btn-account').click();
  await page.locator('#btn-portal-logout').click();
  await page.locator('#portal-login').waitFor();
  assert.equal(await page.locator('#reg-invite').inputValue(), '');
  assert.equal(await page.locator('#portal-login-form').isVisible(), true);
  assert.doesNotMatch(JSON.stringify(requests), /FIRST|SECOND/);
});

test('an invitation is consumed once and registration skips the filled field on return', async () => {
  const requests = await openPortal(null, '#invite=DEMO-123');
  assert.equal(new URL(page.url()).hash, '');
  assert.equal(await page.locator('#reg-invite').inputValue(), 'DEMO-123');
  const focused = () => page.evaluate(() => document.activeElement.id);
  assert.equal(await focused(), 'reg-user');
  await page.locator('[data-auth-mode=login]').click();
  assert.equal(await focused(), 'portal-user');
  await page.locator('[data-auth-mode=register]').click();
  assert.equal(await focused(), 'reg-user');
  assert.doesNotMatch(JSON.stringify(requests), /DEMO-123/);
});

test('what a gift code stands for goes away together with the code', async () => {
  const state = customer();
  await openPortal(null, '#redeem=K7QM-3XRD-9FWT-HB2V', [], { '/api/gift': { open: true }, '/api/gift/look': { name: 'Plus 独享账号', plan: 'plus', days: 28 } });
  const look = page.locator('#reg-gift');
  await look.waitFor();
  assert.match(await look.textContent(), /Plus 独享账号28 天/);
  // Somebody has an account already, signs in and out again.
  await page.route('https://motion.test/api/state', route => route.fulfill({ json: { ...state, serverTime: new Date().toISOString() } }));
  await page.locator('[data-auth-mode=login]').click();
  await page.locator('#portal-user').fill('alice');
  await page.locator('#portal-key').fill('correct horse');
  await page.locator('#portal-login-submit').click();
  await page.locator('#portal-app').waitFor();
  await page.evaluate(() => document.querySelector('#portal-modal')?.close());
  await page.locator('#btn-account').click();
  await page.locator('#btn-portal-logout').click();
  await page.locator('#portal-login').waitFor();
  await page.locator('[data-auth-mode=register]').click();
  assert.equal(await page.locator('#reg-invite').inputValue(), '');
  assert.equal(await look.isVisible(), false);
  assert.equal(await look.textContent(), '');
});

function exclusiveCustomer() {
  return { ...customer(), devices: [{ id: 'd', tenantId: 't', name: '电脑', status: 'active', exclusiveCurrentId: 'a' }],
    exclusiveAccounts: ['a', 'b', 'c'].map(id => ({ id, tenantId: 't', email: id + '@example.test', status: 'assigned',
      planType: 'plus', endsAt: new Date(Date.now() + 86400000).toISOString() })) };
}

test('coming back during an exclusive read-back waits for it instead of asking twice', async () => {
  const state = exclusiveCustomer();
  await openPortal(state);
  const reading = Promise.withResolvers(), resume = Promise.withResolvers();
  let reads = 0;
  await page.route('https://motion.test/api/state', async route => {
    reads++;
    if (reads === 1) { reading.resolve(); await resume.promise; }
    await route.fulfill({ json: { ...state, serverTime: new Date().toISOString() } });
  });
  const toggle = page.locator('[data-exclusive-auto-switch]');
  await toggle.click();
  await reading.promise;
  await page.evaluate(() => document.dispatchEvent(new Event('visibilitychange')));
  resume.resolve();
  await page.waitForSelector('#portal-content[aria-busy=false]');
  assert.equal(reads, 1);
  assert.equal(await toggle.isChecked(), false);
});

test('consecutive accepted changes survive a failed read-back and cancelling another switch', async () => {
  await openPortal(exclusiveCustomer());
  await page.route('https://motion.test/api/state', route => route.fulfill({ status: 503, json: {} }));
  const choice = page.locator('select[data-exclusive-device=d]'), toggle = page.locator('[data-exclusive-auto-switch]');
  await choice.selectOption('b');
  await page.locator('#switch-ok').click();
  await page.waitForSelector('#portal-content[aria-busy=false]');
  assert.equal(await choice.inputValue(), 'b');
  await choice.selectOption('c');
  await page.keyboard.press('Escape');
  await page.waitForSelector('#portal-modal:not([open])', { state: 'attached' });
  const cancelled = await choice.inputValue();
  await toggle.click();
  await page.waitForSelector('#portal-content[aria-busy=false]');
  assert.deepEqual([cancelled, await choice.inputValue(), await toggle.isChecked()], ['b', 'b', true]);
});

test('a device that disappeared while asking cannot be switched', async () => {
  const state = exclusiveCustomer();
  state.devices[0].exclusiveCurrentId = '';
  const requests = await openPortal(state);
  const choice = page.locator('select[data-exclusive-device=d]');
  await choice.selectOption('b');
  state.devices = [];
  await page.evaluate(() => document.dispatchEvent(new Event('visibilitychange')));
  await choice.waitFor({ state: 'detached' });
  await page.locator('#switch-ok').click();
  await page.waitForSelector('#portal-content[aria-busy=false]');
  assert.equal(requests.some(([url]) => url.endsWith('/exclusive/current')), false);
});

test('the console defaults to account login and drops all fields on sign-out', async () => {
  page.setDefaultTimeout(4000);
  await page.setViewportSize({ width: 1280, height: 900 });
  await page.route('https://motion.test/admin/', route => route.fulfill({ path: new URL('../admin/index.html', import.meta.url).pathname }));
  let signedIn = false;
  await page.route('https://motion.test/api/**', route => {
    const path = new URL(route.request().url()).pathname;
    if (path === '/api/auth/login') signedIn = true;
    if (path === '/api/auth/logout') signedIn = false;
    if (path === '/api/state' && !signedIn) return route.fulfill({ status: 401, json: {} });
    return route.fulfill({ json: { role: 'platform', serverTime: new Date().toISOString(), summary: {},
      pools: [], devices: [], tenants: [], accounts: [], grants: [], tokenEvents: [], auditLogs: [], swapRequests: [] } });
  });
  await page.goto('https://motion.test/admin/');
  assert.equal(await page.locator('#login-key').isVisible(), false);
  await page.locator('#login-user').fill('example-user');
  await page.locator('#login-pass').fill('example-password');
  await page.locator('#login-submit').click();
  await page.locator('#btn-logout').click();
  await page.locator('#view-login').waitFor();
  assert.deepEqual(await page.evaluate(() => [...document.querySelectorAll('#login-form input')].map(el => el.value)), ['', '', '', '']);
  assert.deepEqual(await page.evaluate(() => ({ ...localStorage })), {});
  await page.reload();
  await page.locator('#login-user').waitFor();
  assert.equal(await page.evaluate(() => document.activeElement.id), 'login-user');
});

test('a verified renewal removes the reminder and retries only the original payment', async () => {
  const target = { id: 'first', status: 'active', effect: 'exclusive', name: '测试账号', plan: 'plus',
    endsAt: new Date(Date.now() + 86400000).toISOString() };
  const later = { ...target, id: 'later', endsAt: new Date(Date.now() + 7 * 86400000).toISOString() };
  const card = { id: 'card', email: 'a@example.test', status: 'assigned', tenantId: 't', planType: 'plus', quota: [], endsAt: target.endsAt };
  target.cardId = card.id;
  await openPortal({ ...customer(), exclusiveAccounts: [card] }, '', [later, target]);
  const writes = [];
  await page.route('https://motion.test/api/shop', route => route.fulfill({ json: {
    products: [{ id: 'renew', effect: 'exclusive_renew', name: '续费', price: 100, plan: 'plus', days: 28 }],
    wallet: { cash: 200, bonus: 0 } } }));
  await page.route('https://motion.test/api/shop/orders', route => {
    if (route.request().method() === 'GET') return route.fulfill({ json: { orders: [target, later] } });
    writes.push(route.request().postDataJSON());
    target.renewalId = 'done';
    if (writes.length === 1) return route.fulfill({ status: 503, json: {} });
    return route.fulfill({ json: { id: 'done', status: 'queued' } });
  });
  await page.locator('#btn-portal-refresh').click();
  await page.locator('[data-home-renew=first]').click();
  await page.locator('#buy-parent').waitFor();
  assert.equal(await page.locator('#buy-parent').inputValue(), 'first');
  assert.equal(writes.length, 0);
  await page.waitForTimeout(600);
  await page.locator('[form=buy-form][type=submit]').click();
  await page.locator('#portal-modal .modal__check').click();
  await page.locator('#portal-modal').waitFor({ state: 'hidden' });
  assert.equal(writes.length, 2);
  assert.equal(writes[0].parentId, 'first');
  assert.deepEqual(writes[0], writes[1]);
  await page.locator('[data-view=service]').first().click();
  await page.locator('.due').getByText('已续费').waitFor({ timeout: 1500 });
  assert.equal(await page.locator('[data-home-renew]').count(), 0);
});

test('a payment is only offered from a read that succeeded, also for the first visit or an unreadable catalog', async () => {
  const result = await page.evaluate(async () => {
    const { createShop } = await import('/shop.js'), { api } = await import('/api.js');
    const payment = { no: 'first', amount: 100, status: 'pending', expiresAt: '2030-01-01' };
    const offline = async () => { throw Error('offline'); }, wallet = async () => ({ wallet: { cash: 0, bonus: 0 }, topups: [payment], entries: [] }), catalog = async () => ({ products: [] });
    api.orders = async () => ({ orders: [] });
    const shop = createShop({ root, toast() {}, now: () => 0 });
    const flush = () => new Promise(resolve => setTimeout(resolve, 0));
    const offer = () => root.querySelector('#topup-status a')?.getAttribute('href') ?? [...root.querySelectorAll('button')].map(b => b.textContent).join();
    const offers = [];
    for (const [w, c] of [[offline, catalog], [wallet, offline], [wallet, catalog]]) {
      api.wallet = w; api.shop = c;
      if (offers.length) root.querySelector('[data-reload]').click(); else shop.show('wallet', { paid: true });
      await flush();
      offers.push(offer());
    }
    shop.reset();
    return offers;
  });
  assert.deepEqual(result, ['重试', '重试', '/pay/first']);
});

test('a double tap on a purchase cannot pay in the dialog it opens, a tap of its own can', async () => {
  await page.setViewportSize({ width: 390, height: 844 });
  await openPortal(customer());
  const orders = [];
  await page.route('https://motion.test/api/shop', route => route.fulfill({ json: {
    products: [{ id: 'p', effect: 'exclusive', name: 'Plus', plan: 'plus', price: 100, days: 28, stock: 1 }], wallet: { cash: 1000, bonus: 0 },
  } }));
  await page.route('https://motion.test/api/shop/orders', route => route.request().method() === 'GET' ? route.fulfill({ json: { orders: [] } })
    : (orders.push(route.request().postDataJSON()), route.fulfill({ json: { id: 'o', status: 'active' } })));
  await page.locator('#portal-nav [data-view=shop]').click();
  const buy = page.locator('[data-buy=p]'), pay = page.locator('[form=buy-form][type=submit]');
  await buy.click();
  const at = await pay.boundingBox();
  await page.locator('#portal-modal [data-modal-cancel]').click();
  await page.locator('#portal-modal').waitFor({ state: 'hidden' });
  // The page can stand so that both buttons share a place.
  const x = at.x + at.width / 2, y = at.y + at.height / 2;
  await buy.evaluate((el, y) => { document.querySelector('#portal-shop').style.padding = '900px 0'; const r = el.getBoundingClientRect(); scrollBy({ top: r.top + r.height / 2 - y, behavior: 'instant' }); }, y);
  assert.ok(await page.evaluate(([x, y]) => !!document.elementFromPoint(x, y).closest('[data-buy=p]'), [x, y]), 'the buttons overlap');
  await page.mouse.click(x, y);
  await pay.waitFor();
  await page.mouse.click(x, y);
  await pay.press('Enter');
  assert.deepEqual([orders.length, await pay.isEnabled()], [0, true]);
  await page.waitForTimeout(600);
  await page.mouse.click(x, y);
  await page.locator('#portal-modal').waitFor({ state: 'hidden' });
  assert.equal(orders.length, 1);
});

test('buying from the bills leaves nothing old to pay until they are read again', async () => {
  const result = await page.evaluate(async () => {
    const { createShop } = await import('/shop.js'), { api } = await import('/api.js');
    const make = no => ({ no, amount: 100, status: 'pending', expiresAt: '2030-01-01' });
    const product = { id: 'r', name: '续费', effect: 'exclusive_renew', plan: 'plus', price: 500, days: 28 };
    let topups = [make('old')], gate = null, down = false;
    api.shop = async () => ({ products: [product], wallet: { cash: 0, bonus: 0 }, canTopup: true, topupMin: 100, topupMax: 5000 });
    api.orders = async () => ({ orders: [{ id: 'o', name: 'Plus', plan: 'plus', effect: 'exclusive', status: 'active', endsAt: '2030-01-01' }] });
    api.wallet = async () => { if (gate) await gate; if (down) throw Error('offline'); return { wallet: { cash: 0, bonus: 0 }, topups: [...topups], entries: [] }; };
    api.createTopup = async () => { topups = [make('new'), ...topups]; return { topup: make('new'), payUrl: '/pay/new' }; };
    window.open = () => null;
    const flush = async () => { for (let i = 0; i < 6; i++) await new Promise(resolve => setTimeout(resolve, 0)); };
    const shop = createShop({ root, modal: controller, toast() {}, now: () => 0, refresh() {}, go: (...args) => shop.show(...args),
      open: (title, bodyHTML, footHTML) => controller.open({ title, bodyHTML, footHTML }) });
    const state = () => [root.querySelector('#topup-status a')?.getAttribute('href') ?? 'none', root.inert];
    const press = async selector => { document.querySelector(selector).click(); await flush(); };
    const results = [];
    for (const button of ['#buy-topup', '[form="buy-form"]']) {
      topups = [make('old')]; shop.show('wallet'); await flush();
      root.querySelector('[data-bills=orders]').click(); results.push(state());
      await press('[data-renew]');
      let open; gate = new Promise(resolve => { open = resolve; });
      await press(button); results.push(state());
      root.querySelector('[data-bills=topups]').click(); results.push(state());
      gate = null; open(); await flush(); results.push(state());
    }
    // The amount to top up follows the answer. A failed read leaves only the way to try again.
    shop.show('wallet'); await flush(); await press('[data-renew]'); down = true; await press('#buy-topup'); results.push(state(), root.textContent);
    down = false; await press('[data-reload]'); results.push(state(), root.querySelector('#topup-amount').value);
    shop.reset();
    return results;
  });
  assert.deepEqual(result, [['/pay/old', false], ['none', true], ['none', true], ['/pay/old', false],
    ['/pay/old', false], ['none', true], ['none', true], ['/pay/new', false],
    ['none', false], 'offline重试', ['/pay/new', false], '5.00']);
});

test('refresh on usage reloads the report without opening a shop view', async () => {
  const requests = await openPortal(customer());
  await page.locator('[data-home-go=usage]').click();
  await page.locator('#pu-summary .empty').waitFor();
  const count = () => requests.filter(([url]) => url.includes('/api/usage/report')).length;
  const before = count();
  const refreshed = page.waitForResponse(r => r.url().includes('/api/usage/report'));
  await page.locator('#btn-portal-refresh').click();
  await refreshed;
  assert.equal(count(), before + 1);
  assert.equal(await page.locator('#portal-usage').isVisible(), true);
});

test('coming back to the portal after a while says nothing unless the server really stays away', async () => {
  await page.clock.install();
  await page.addInitScript(() => { window.away = false; Object.defineProperty(document, 'hidden', { get: () => away }); });
  await openPortal(customer());
  const show = away => page.evaluate((away) => { window.away = away; document.dispatchEvent(new Event('visibilitychange')); }, away);
  const said = () => page.locator('#sync-warning').evaluate(el => el.hidden ? '' : el.textContent);
  let answers = [], reads = 0;
  await page.route('https://motion.test/api/state', async (route) => {
    reads++;
    if (answers.shift() === 'fail') return route.abort();
    return route.fulfill({ json: { ...customer(), serverTime: new Date(Date.now() + 36e5).toISOString() } });
  });
  const read = async n => { for (let i = 0; reads < n; i++) { assert.ok(i < 400, `read ${n} was not asked for`); await new Promise(resolve => setTimeout(resolve, 10)); } await page.evaluate(() => fetch('/api/invite').catch(() => {})); };
  await show(true); await page.clock.runFor(300000);
  assert.deepEqual([reads, await said()], [0, '']);
  answers = ['fail', 'ok'];
  await show(false); await read(1); assert.equal(await said(), '');
  await page.clock.runFor(8000); await read(2); assert.equal(await said(), '');
  await show(true); await page.clock.runFor(300000); answers = ['fail', 'fail', 'ok'];
  await show(false); await read(3); assert.equal(await said(), '');
  await page.clock.runFor(8000); await read(4);
  await page.locator('#sync-warning').getByText('正在自动重试').waitFor();
  await page.clock.runFor(8000); await read(5);
  await page.locator('#sync-warning').waitFor({ state: 'hidden' });
});

test('the page of addresses counts failures in a row, also while somebody has text selected', async () => {
  const said = await page.evaluate(async () => {
    const { createIPAdmin } = await import('/admin/ip.js'), { api } = await import('/api.js');
    let poll, down = false;
    window.setInterval = (fn) => { poll = fn; return 1; };
    api.ipOverview = async () => {
      if (down) throw Object.assign(Error('连不上'), { status: 0 });
      return { serverTime: '2026-12-24T00:00:00Z', computers: [], rules: { region: 'off', score: 'off', countries: [], line: 60 }, used: 0, quota: 1, geo: null };
    };
    const ip = createIPAdmin({ workspace: root, snapshot: () => ({ devices: [], tenants: [] }), egress: { close() {} }, preserveView: fn => fn(), onHead() {}, redraw() {} });
    const flush = () => new Promise(resolve => setTimeout(resolve, 10));
    ip.show(); await flush();
    getSelection().selectAllChildren(root.querySelector('.empty__title'));
    const out = [getSelection().isCollapsed];
    for (const fails of [true, false, true, true, false]) { down = fails; poll(); await flush(); out.push(root.querySelector('#ip-notes').textContent.slice(0, 3)); }
    return out;
  });
  assert.deepEqual(said, [false, '', '', '', '连不上', '']);
});

test('an administrator previewing an empty customer stays on services', async () => {
  await openPortal({ ...customer(), role: 'platform', tenantId: '' });
  await page.locator('#portal-tenant-select').selectOption('t');
  await page.getByText('还没有账号', { exact: true }).waitFor();
  assert.equal(await page.locator('[data-home-go=shop]').count(), 0);
  assert.equal(await page.locator('#portal-nav').isVisible(), false);
  assert.equal(await page.locator('[data-home-go=usage]').isVisible(), true);
});

test('a wallet read that settles a payment leaves usable bill filters if the next read fails', async () => {
  const result = await page.evaluate(async () => {
    const { createShop } = await import('/shop.js'), { api } = await import('/api.js');
    const pending = { no: 't', amount: 100, status: 'pending', expiresAt: '2030-01-01' };
    api.shop = async () => ({ products: [] });
    api.orders = async () => ({ orders: [] });
    let reads = 0;
    api.wallet = async () => {
      if (++reads > 2) throw Error('offline');
      return { wallet: { cash: reads === 1 ? 0 : 100, bonus: 0 }, entries: [],
        topups: [reads === 1 ? pending : { ...pending, status: 'paid' }] };
    };
    const shop = createShop({ root, toast() {}, now: () => 0 });
    const flush = () => new Promise(resolve => setTimeout(resolve, 0));
    shop.show('wallet');
    await flush();
    shop.show('wallet');
    await flush();
    root.querySelector('[data-bills=topups]').click();
    return [root.querySelector('.lead__sum').textContent, root.querySelector('.bill__note')?.textContent, !!root.querySelector('[data-check-topup]')];
  });
  assert.deepEqual(result, ['¥1.00', '已到账', false]);
});

test('slow orders do not hold up money or overwrite another visit', async () => {
  const result = await page.evaluate(async () => {
    const { createShop } = await import('/shop.js'), { api } = await import('/api.js');
    api.shop = async () => ({ products: [], canTopup: true, topupMin: 100, topupMax: 50000 });
    api.wallet = async () => ({ wallet: { cash: 350, bonus: 0 }, entries: [], topups: [] });
    let finish;
    api.orders = () => new Promise(resolve => { finish = resolve; });
    const shop = createShop({ root, toast() {} });
    const flush = () => new Promise(resolve => setTimeout(resolve, 0));
    shop.show('wallet');
    await flush();
    const amount = root.querySelector('#topup-amount');
    if (!amount) return 'blocked';
    amount.value = '5';
    amount.focus();
    finish({ orders: [{ id: 'a', name: 'A', status: 'queued' }] });
    await flush();
    const seen = [root.querySelector('.lead__sum').textContent, document.activeElement === amount, amount.value];
    root.querySelector('[data-bills=orders]').click();
    shop.show('wallet');
    await flush();
    const previous = finish;
    api.orders = async () => ({ orders: [{ id: 'b', name: 'B', status: 'queued' }] });
    shop.show('wallet');
    await flush();
    previous({ orders: [] });
    await flush();
    return [...seen, root.querySelector('[data-cancel-order]')?.dataset.cancelOrder];
  });
  assert.deepEqual(result, ['¥3.50', true, '5', 'b']);
});

test('the device menu takes keyboard focus back after cancelling a dialog at 320px', async () => {
  await page.setViewportSize({ width: 320, height: 650 });
  await openPortal(exclusiveCustomer());
  const trigger = page.locator('[popovertarget="menu-pc-d"]');
  await trigger.focus();
  await page.keyboard.press('Enter');
  await page.waitForFunction(() => document.activeElement.hasAttribute('data-p-revoke'));
  await page.keyboard.press('Enter');
  await page.locator('#portal-modal[open]').waitFor();
  await page.keyboard.press('Escape');
  await page.locator('#portal-modal[open]').waitFor({ state: 'detached' });
  assert.equal(await trigger.evaluate(el => document.activeElement === el), true);
  assert.equal(await page.evaluate(() => document.documentElement.scrollWidth), 320);
});

test('a remembered wallet takes no payment for a product until it was read, then the way back is kept', async () => {
  const result = await page.evaluate(async () => {
    const { createShop } = await import('/shop.js'), { api } = await import('/api.js');
    const wallet = { cash: 0, bonus: 0 };
    let open, made = 0;
    api.shop = async () => ({ products: [], wallet, canTopup: true, topupMin: 100, topupMax: 5000 });
    api.orders = async () => ({ orders: [] });
    const answer = { wallet, entries: [], topups: [] };
    api.wallet = async () => answer;
    api.createTopup = async () => { made++; return { topup: { no: 'a', amount: 200, status: 'pending', expiresAt: '2030-01-01' } }; };
    api.checkTopup = async () => ({ no: 'a', amount: 200, status: 'paid' });
    window.open = () => null;
    const sent = [];
    const shop = createShop({ root, toast() {}, now: () => 0, go: (page, item) => sent.push([page, item.id, item.parent]) });
    const flush = () => new Promise(resolve => setTimeout(resolve, 0));
    const topUp = async () => { root.querySelector('#topup-form button').click(); await flush(); };
    shop.show('wallet');
    await flush();
    shop.hide();
    api.wallet = () => new Promise(resolve => { open = () => resolve(answer); });
    shop.show('wallet', { short: 200, id: 'p', parent: 'o' });
    root.querySelector('#topup-amount').value = '9';
    await topUp();
    const before = made;
    root.querySelector('#topup-amount').value = '';
    open(); await flush();
    const amount = root.querySelector('#topup-amount').value, focused = document.activeElement.id;
    await topUp();
    root.querySelector('[data-check-topup]').click();
    await flush();
    shop.reset();
    return [before, amount, focused, made, sent];
  });
  assert.deepEqual(result, [0, '2.00', 'topup-amount', 1, [['shop', 'p', 'o']]]);
});

test('single and manual products keep their whole description without a comparison', async () => {
  await page.setViewportSize({ width: 320, height: 640 });
  const result = await page.evaluate(async () => {
    const { createShop } = await import('/shop.js'), { api } = await import('/api.js');
    const base = { plan: 'plus', price: 100, stock: 1, days: 28, description: 'a'.repeat(60) + '\n内容：<测试>' };
    api.shop = async () => ({ products: [{ ...base, id: 'p', effect: 'exclusive' },
      { ...base, id: 'm', name: 'b'.repeat(50), effect: 'manual' }] });
    api.orders = async () => ({ orders: [] });
    createShop({ root, toast() {} }).show('shop');
    await new Promise(resolve => setTimeout(resolve, 0));
    return [...root.querySelectorAll('.product')].map(el =>
      [el.textContent.includes('内容：<测试>'), el.scrollWidth <= el.clientWidth]);
  });
  assert.deepEqual(result, [[true, true], [true, true]]);
});

test('the usage retry stays reachable from home when a report fails', async () => {
  const requests = await openPortal(customer());
  await page.route('https://motion.test/api/usage/report**', r => r.fulfill({ status: 503, json: { error: 'offline' } }));
  await page.locator('#btn-portal-refresh').click();
  await page.locator('#pu-summary [data-retry]').waitFor({ state: 'attached' });
  assert.equal(await page.locator('[data-home-go=usage]').isVisible(), true);
  await page.locator('[data-home-go=usage]').click();
  await page.unroute('https://motion.test/api/usage/report**');
  await page.locator('#pu-summary [data-retry]').click();
  await page.locator('#pu-summary .empty').waitFor();
  assert.ok(requests.some(([url]) => url.includes('/api/usage/report')));
});

test('a product sold out during a top-up cannot reopen as a queue purchase', async () => {
  const shown = await page.evaluate(async () => {
    const { createShop } = await import('/shop.js'), { api } = await import('/api.js');
    const p = { id: 'p', effect: 'exclusive', plan: 'plus', price: 100, stock: 0, allowQueue: false };
    api.shop = async () => ({ products: [p], wallet: { cash: 100, bonus: 0 } });
    api.orders = async () => ({ orders: [] });
    const dialogs = [];
    const shop = createShop({ root, toast() {}, open: title => dialogs.push(title) });
    shop.show('shop', { id: p.id });
    await new Promise(resolve => setTimeout(resolve, 0));
    return [root.querySelector('[data-buy]').disabled, dialogs];
  });
  assert.deepEqual(shown, [true, []]);
});

test('other renewals can reach a second plan and alternate products for the same plan', async () => {
  const result = await page.evaluate(async () => {
    const { createShop } = await import('/shop.js'), { api } = await import('/api.js');
    const products = ['plus', 'plus', 'pro'].map((plan, i) => ({
      id: 'p' + i, name: '续费' + i, effect: 'exclusive_renew', plan, price: 100 + i,
    }));
    api.shop = async () => ({ products, wallet: { cash: 200, bonus: 0 } });
    api.orders = async () => ({ orders: products.map((p, i) => ({ id: 'o' + i, name: '账号' + i, plan: p.plan,
      effect: 'exclusive', status: 'active', endsAt: '2030-01-0' + (i + 1) })) });
    const opened = [];
    const shop = createShop({ root, toast() {}, open: (title, body) => opened.push(body.match(/续费\d/)[0]) });
    shop.show('shop');
    await new Promise(resolve => setTimeout(resolve, 0));
    for (const el of root.querySelectorAll('[data-buy], [data-renew]')) el.click();
    return [opened.sort(), root.textContent.includes('暂无上架商品')];
  });
  assert.deepEqual(result, [['续费0', '续费1', '续费2'], false]);
});

test('a slow home read cannot replace the wallet balance shown in the header', async () => {
  await openPortal(customer());
  const balances = await page.evaluate(async () => {
    const { api } = await import('/api.js');
    const flush = () => new Promise(resolve => setTimeout(resolve, 0));
    const old = { products: [], wallet: { cash: 100, bonus: 0 } };
    let finish;
    api.shop = () => new Promise(resolve => { finish = () => resolve(old); });
    api.orders = async () => ({ orders: [] });
    document.querySelector('#btn-portal-refresh').click();
    api.shop = async () => old;
    api.wallet = async () => ({ wallet: { cash: 200, bonus: 0 }, topups: [], entries: [] });
    document.querySelector('[data-view=wallet]').click();
    await flush();
    const balance = () => document.querySelector('#site-balance').textContent;
    const fresh = balance();
    finish();
    await flush();
    document.querySelector('[data-view=service]').click();
    return [fresh, balance()];
  });
  assert.deepEqual(balances, ['¥2.00', '¥2.00']);
});

test('renewing from the bills reckons with a balance read after the click, not with the one on the page', async () => {
  const result = await page.evaluate(async () => {
    const { createShop } = await import('/shop.js'), { api } = await import('/api.js');
    const flush = async () => { for (let i = 0; i < 6; i++) await new Promise(resolve => setTimeout(resolve, 0)); };
    const product = { id: 'r', name: '续费', effect: 'exclusive_renew', plan: 'plus', price: 500, days: 28 };
    const order = { id: 'b', name: 'Plus', plan: 'plus', effect: 'exclusive', endsAt: '2030-01-01', paidAt: '2026-12-01', cash: 0, bonus: 0 };
    let cash = 0, status = 'queued', gate = null;
    api.shop = async () => ({ products: [product], wallet: { cash, bonus: 0 }, canTopup: true, topupMin: 100, topupMax: 5000 });
    api.orders = async () => ({ orders: [{ ...order, status }] });
    api.wallet = async () => { const answer = { wallet: { cash, bonus: 0 }, entries: [], topups: [] }; if (gate) await gate; return answer; };
    const sent = [];
    api.createTopup = async body => { sent.push(['topup', body.amount]); return { topup: {}, payUrl: '' }; };
    api.placeOrder = async body => { sent.push(['order', body.price, body.parentId]); return { status: 'queued' }; };
    const shop = createShop({ root, modal: controller, toast() {}, now: () => 0, refresh() {}, go: (...args) => shop.show(...args),
      open: (title, bodyHTML, footHTML) => controller.open({ title, bodyHTML, footHTML }) });
    shop.show('wallet'); await flush();
    root.querySelector('[data-bills=orders]').click();
    // A refund arrives and the order starts. The orders say so before the wallet does.
    cash = 500; status = 'active';
    let open; gate = new Promise(resolve => { open = resolve; });
    shop.show('wallet'); await flush();
    const seen = root.querySelector('.lead__sum').textContent;
    root.querySelector('[data-renew=b]').click(); await flush();
    const paying = document.querySelector('[form="buy-form"]').textContent;
    document.querySelector('#buy-form').requestSubmit(); gate = null; open(); await flush();
    shop.reset();
    return [seen, paying, sent];
  });
  assert.deepEqual(result, ['¥0.00', '付款 ¥5.00', [['order', 500, 'b']]]);
});

test('keyboard focus stays on the visible account at phone width and returns on Escape', async () => {
  page.setDefaultTimeout(3000);
  await page.setViewportSize({ width: 320, height: 640 });
  await page.emulateMedia({ reducedMotion: 'reduce' });
  await page.route('https://motion.test/admin/', route => route.fulfill({ path: new URL('../admin/index.html', import.meta.url).pathname }));
  await page.route('https://motion.test/api/**', route => route.fulfill({ json: {
    role: 'platform', serverTime: new Date().toISOString(), summary: {}, pools: [], devices: [], tenants: [],
    accounts: [{ id: 'a', label: '测试账号', mode: 'idle', poolIds: [] }], grants: [], tokenEvents: [], auditLogs: [],
  } }));
  await page.goto('https://motion.test/admin/');
  await page.locator('#btn-mobile-menu').click();
  await page.locator('#sidebar-nav [data-tab=accounts]').click();
  const row = page.locator('[data-account-open="pool:a"]');
  await row.press('Enter');
  await page.locator('#account-detail.is-open').waitFor();
  assert.equal(await page.evaluate(() => document.documentElement.scrollWidth), 320);
  await page.keyboard.press('Shift+Tab');
  assert.equal(await page.locator('#account-detail').evaluate(el => el.contains(document.activeElement)), true);
  await page.keyboard.press('Escape');
  assert.equal(await row.evaluate(el => el === document.activeElement), true);
});

const ipComputer = { id: 'd', tenantId: 't', tenant: '测试', name: '电脑', ip: '192.0.2.1', country: 'CN', rules: ['region'], switches: 0 };
async function openIP() {
  page.setDefaultTimeout(4000);
  await page.setViewportSize({ width: 1280, height: 900 });
  await page.emulateMedia({ reducedMotion: 'reduce' });
  const overview = { rules: { region: 'observe', score: 'observe', line: 60, countries: ['CN'], version: 1 },
    computers: [ipComputer], used: 0, quota: 500 };
  await page.route('https://motion.test/admin/', route => route.fulfill({ path: new URL('../admin/index.html', import.meta.url).pathname }));
  await page.route('https://motion.test/api/**', route => {
    const path = new URL(route.request().url()).pathname;
    const state = { role: 'platform', summary: {}, pools: [], devices: [], tenants: [{ id: 't', name: '测试' }],
      accounts: [], grants: [], tokenEvents: [], auditLogs: [], swapRequests: [] };
    return route.fulfill({ json: { ...(path.endsWith('/ip/overview') ? overview : state), serverTime: new Date().toISOString() } });
  });
  await page.goto('https://motion.test/admin/');
  await page.locator('#sidebar-nav [data-tab=devices]').click();
  await page.locator('#sub-nav [data-tab=egress]').click();
  await page.locator('[data-ip-open]').waitFor();
  if (process.env.IP_SHOT) await page.screenshot({ path: process.env.IP_SHOT });
  return overview;
}

test('IP rules lock the whole preview, require a fresh click after 409 and block uncertain repeats', async () => {
  await openIP();
  const preview = Promise.withResolvers(), writes = [];
  await page.route('**/ip/rules/preview', route => preview.promise.then(() => route.fulfill({ json: { computers: [ipComputer] } })));
  await page.route('**/ip/rules', route => {
    writes.push(route.request().postDataJSON().confirm);
    if (writes.length === 1) return route.fulfill({ status: 409, json: { code: 'ip_list_changed', error: '重新确认',
      computers: [{ ...ipComputer, id: 'other', name: '另一台' }] } });
    return route.abort();
  });
  await page.locator('[data-ip-rules]').click();
  await page.locator('[data-ip-stage=region][data-to=pause]').click();
  await page.locator('#ip-save').click();
  const locked = await page.locator('#ip-line, #modal-foot [data-modal-cancel]').evaluateAll(nodes => nodes.every(n => n.disabled || n.closest('[inert]')));
  preview.resolve();
  assert.ok(locked);
  const ok = page.locator('#ip-sure');
  await ok.waitFor();
  await ok.evaluate(el => el.click());
  assert.deepEqual(writes, []);
  await ok.click();
  await page.getByText('另一台').waitFor();
  await ok.evaluate(el => el.click());
  assert.deepEqual(writes, [['d']]);
  await ok.click();
  await page.locator('#modal[data-phase=uncertain]').waitFor();
  assert.ok(await ok.isDisabled());
  assert.deepEqual(writes, [['d'], ['other']]);
});

test('IP continuation follows the displayed card and retires a superseded pause after a lost reply', async () => {
  const state = exclusiveCustomer();
  const pause = { text: '评分低', title: '评分', notice: '确认', canContinue: true, cardId: 'b', heldAt: 17, line: 60 };
  state.ipPaused = { d: pause };
  await openPortal(state);
  const launch = page.locator('[data-ip-continue]');
  assert.equal(await launch.count(), 0);
  pause.cardId = 'a';
  await page.locator('#btn-portal-refresh').click();
  await launch.click();
  const sent = [];
  await page.route('**/api/ip/continue', route => {
    sent.push(route.request().postDataJSON());
    pause.heldAt++;
    return route.abort();
  });
  await page.locator('#ip-go-on').click();
  await page.locator('#portal-modal .modal__check').click();
  await page.locator('#portal-modal').waitFor({ state: 'hidden' });
  assert.deepEqual(sent, [{ deviceId: 'd', cardId: 'a', heldAt: 17, line: 60 }]);
  await launch.click();
  pause.cardId = 'b';
  await page.evaluate(() => document.dispatchEvent(new Event('visibilitychange')));
  await page.locator('#portal-modal').waitFor({ state: 'hidden' });
  assert.equal(sent.length, 1);
});

test('IP details discard old lookups on re-entry and clear the heading and report on logout', async () => {
  await openIP();
  const answer = { users: [], history: [], latest: { cleanip_score: 78, report_url: 'https://cleanip.io/report/192.0.2.1' } };
  await page.route('**/ip/address?*', route => route.fulfill({ json: answer }));
  const open = async () => {
    await page.locator('[data-ip-address]').click();
    await page.locator('#page-actions a').waitFor();
  };
  await open();
  await page.evaluate(async () => {
    const { api } = await import('/api.js');
    api.ipLookup = () => new Promise(resolve => { window.done = resolve; });
  });
  await page.locator('[data-ip-lookup]').click();
  await page.locator('#page-back').click();
  await open();
  await page.evaluate(() => window.done({ users: [], history: [], latest: { cleanip_score: 11 } }));
  const latest = await page.locator('.ip-big').first().textContent();
  await page.locator('#btn-logout').click();
  await page.locator('#view-login').waitFor();
  assert.equal(await page.locator('#view-app').evaluate(el => el.innerHTML.includes('192.0.2.1')), false);
  assert.equal(await page.locator('#page-actions').innerHTML(), '');
  assert.equal(latest, '78');
});

test('IP overview drops the selected detail on a refused refresh', async () => {
  await openIP();
  await page.route('**/ip/overview*', route => route.fulfill({ status: 403, json: { error: '不可用' } }));
  await page.evaluate(() => document.dispatchEvent(new Event('visibilitychange')));
  await page.waitForFunction(() => !document.querySelector('[data-ip-open]'));
  assert.equal(await page.locator('#workspace').evaluate(el => el.innerHTML.includes('192.0.2.1')), false);
});

test('IP polling preserves an open menu, the focused row and a selected address across regrouping', async () => {
  await openIP();
  const result = await page.evaluate(async () => {
    const { api } = await import('/api.js');
    const overview = await api.ipOverview({});
    const row = document.querySelector('[data-ip-open]');
    const menu = document.querySelector('#ip-list [popover]');
    const button = document.querySelector('#ip-list [popovertarget]');
    const address = document.querySelector('#ip-list .ip-mono');
    api.ipOverview = async () => ({ ...overview, computers: [{ ...overview.computers[0], rules: [], ip: '192.0.2.2' }] });
    const poll = async () => {
      document.dispatchEvent(new Event('visibilitychange'));
      await new Promise(resolve => setTimeout(resolve, 25));
    };
    button.click();
    await poll();
    const open = menu.matches(':popover-open');
    menu.hidePopover();
    getSelection().selectAllChildren(address);
    await poll();
    const selected = getSelection().toString();
    getSelection().removeAllRanges();
    row.focus();
    await poll();
    const focused = document.activeElement.dataset.ipOpen === 'd';
    return [open, focused, selected, document.querySelector('#ip-list .ip-mono').textContent];
  });
  assert.deepEqual(result, [true, true, '192.0.2.1', '192.0.2.2']);
});

test('IP detail keeps the keyboard on the phone screen until Escape', async () => {
  await openIP();
  await page.setViewportSize({ width: 320, height: 640 });
  await page.emulateMedia({ colorScheme: 'dark' });
  const row = page.locator('[data-ip-open]');
  await row.press('Enter');
  await page.locator('#ip-detail.is-open').waitFor();
  assert.equal(await page.evaluate(() => document.documentElement.scrollWidth), 320);
  await page.keyboard.press('Shift+Tab');
  assert.equal(await page.locator('#ip-detail').evaluate(el => el.contains(document.activeElement)), true);
  await page.keyboard.press('Escape');
  assert.equal(await row.evaluate(el => el === document.activeElement), true);
});

test('IP detail moves focus off the covered row when the viewport narrows', async () => {
  await openIP();
  await page.locator('[data-ip-open]').press('Enter');
  await page.setViewportSize({ width: 375, height: 640 });
  await page.waitForFunction(() => document.activeElement.id === 'detail-title');
});

test('IP service failure dismisses an empty phone drawer and exposes the error', async () => {
  const overview = await openIP();
  await page.setViewportSize({ width: 375, height: 650 });
  await page.locator('[data-ip-open]').press('Enter');
  await page.locator('#ip-detail.is-open').waitFor();
  await page.route('**/ip/overview*', route => route.fulfill({ json: { ...overview, computers: [], problem: '暂不可用' } }));
  await page.evaluate(() => document.dispatchEvent(new Event('visibilitychange')));
  await page.locator('#ip-notes').getByText('暂不可用').waitFor();
  assert.equal(await page.locator('#ip-detail.is-open').count(), 0);
  assert.equal(await page.locator('#ip-detail').innerHTML(), '');
});

test('IP evidence stays in the order dialog and cover sends just one confirmed action', async () => {
  const result = await page.evaluate(async () => {
    const { createShopAdmin } = await import('/admin/shop.js'), { api } = await import('/api.js');
    const calls = [], flush = () => new Promise(resolve => setTimeout(resolve, 0));
    api.shopAdmin = async () => ({ events: [], exclusion: { device: '电脑 & 平板', waivedIp: '192.0.2.1', usedIp: '192.0.2.2',
      closedAt: 5000, waivedAt: 100, usedFrom: 400, usedTo: 800, waivedScore: 36, usedScore: 40, notice: '确认' } });
    api.shopChange = async (...args) => { calls.push(args); return { ok: true }; };
    const admin = createShopAdmin({ workspace: () => root, dialogs: controller, toast() {}, snapshot: () => ({}),
      openModal: (title, bodyHTML, footHTML) => controller.open({ title, bodyHTML, footHTML }) });
    admin.order({ id: 'order', effect: 'exclusive', status: 'active', name: 'Plus', tenantName: '测试', excluded: true, cash: 1, bonus: 0 });
    await flush();
    const evidence = document.querySelector('.shop-out').textContent;
    document.querySelector('[data-order-action=cover]').click();
    const before = [calls.length, document.body.textContent.includes('192.0.2.')];
    const confirm = document.querySelector('[form=shop-edit]');
    confirm.click();
    confirm.click();
    await flush();
    return { evidence, before, calls };
  });
  assert.match(result.evidence, /电脑 & 平板.*192\.0\.2\.1.*192\.0\.2\.2/s);
  assert.deepEqual(result.before, [0, false]);
  assert.deepEqual(result.calls, [['POST', '/orders/order/cover', {}]]);
});

// A shop with two coupons for one product, and what the page asks the server for.
const couponShop = async (balance, act) => page.evaluate(async ([balance, act]) => {
  const { createShop } = await import('/shop.js'), { api } = await import('/api.js');
  const day = 864e5, end = n => new Date(Math.ceil(Date.now() / day + n) * day).toISOString(), sent = [], went = [], said = [];
  const coupons = [{ id: 'big', name: '补偿券', amount: 1000, expiresAt: end(20), state: 'open', tell: 'new' }, { id: 'small', name: '新人券', amount: 500, expiresAt: end(9), state: 'open' }];
  const world = { products: [{ id: 'p', name: '商品', effect: 'manual', price: 6800, version: 3, ownName: '普通价', coupons: [{ id: 'big', off: 1000, price: 5800 }, { id: 'small', off: 500, price: 6300 }] }],
    wallet: { cash: balance, bonus: 0 }, lastOrder: 'last', canTopup: true, topupMin: 100, topupMax: 200000, redeem: true, coupons };
  let topups = [];
  api.shop = async () => structuredClone(world);
  api.orders = async () => ({ orders: [], next: 0 });
  api.wallet = async () => ({ wallet: { ...world.wallet }, topups, entries: [] });
  api.couponsSeen = async (ids) => { sent.push(['seen', ...ids]); return { ok: true }; };
  api.placeOrder = async (body) => { const { idem, ...rest } = body; sent.push(['order', rest]); if (api.refuse) throw Object.assign(new Error('优惠券已过期，请确认新的价格'), { status: 409, code: api.refuse }); return { status: 'queued' }; };
  api.createTopup = async (body) => { const { idem, ...rest } = body; sent.push(['topup', rest]); return { topup: { no: '1', status: 'pending', amount: body.amount, createdAt: end(0), expiresAt: end(1), purchase: { ...rest.buy, name: '商品', status: 'waiting' } }, payUrl: '/pay/1' }; };
  window.open = () => ({ closed: false, close() {}, location: { replace: url => went.push(url) } });
  const flush = () => new Promise(resolve => setTimeout(resolve, 5));
  let shop;
  window.controller.close();
  const root = document.createElement('main'); // of its own, also the second time
  document.querySelector('main').replaceWith(root);
  const modal = window.controller, open = (title, bodyHTML, footHTML = '') => modal.open({ title, bodyHTML, footHTML });
  shop = createShop({ root, open, modal, toast: text => said.push(text), refresh() {}, go: (page, purchase) => { went.push([page, purchase]); shop.show(page, purchase); } });
  shop.show('shop');
  await flush();
  const dialog = document.querySelector('dialog'), text = () => dialog.textContent.replace(/\s+/g, ' ');
  const pick = (value) => { const s = dialog.querySelector('#buy-coupon'); s.focus(); s.value = value; s.dispatchEvent(new Event('change', { bubbles: true })); };
  const press = sel => document.querySelector(sel).click();
  return new Function('ctx', `return (async () => { const { root, api, world, sent, went, said, flush, dialog, text, pick, press, show, setTopups } = ctx; ${act} })()`)({ root, api, world, sent, went, said, flush, dialog, text, pick, press, show: page => shop.show(page), setTopups: v => { topups = v; } });
}, [balance, act]);

test('the price in the shop, in the window and in the request is the one with the chosen coupon', async () => {
  const out = await couponShop(20000, `
    const shown = [root.querySelector('.product__price').textContent, root.querySelectorAll('.ticket').length];
    press('[data-buy]'); await flush();
    const first = text();
    pick('small'); const second = [text(), document.activeElement.id];
    pick(''); const none = text();
    pick('big'); press('[form="buy-form"][type=submit]'); await flush();
    return { shown, first, second, none, sent, said };`);
  assert.deepEqual(out.shown, ['¥58普通价 ¥68', 2]);
  assert.match(out.first, /普通价¥68\.00优惠券-¥10\.00价格¥58\.00账户余额¥200\.00 付款后余额¥142\.00.*付款 ¥58\.00/);
  assert.match(out.second[0], /优惠券-¥5\.00价格¥63\.00.*付款 ¥63\.00/);
  assert.equal(out.second[1], 'buy-coupon', 'the keyboard stays where it was');
  assert.match(out.none, /这次不用\s*价格¥68\.00.*付款 ¥68\.00/);
  assert.deepEqual(out.sent, [['seen', 'big'], ['order', { productId: 'p', parentId: '', price: 5800, seen: { after: 'last', version: 3 }, coupon: 'big' }]]);
});

test('without a coupon the request does not mention one', async () => {
  const out = await couponShop(20000, `press('[data-buy]'); await flush(); pick(''); press('[form="buy-form"][type=submit]'); await flush(); return sent;`);
  assert.deepEqual(out[1], ['order', { productId: 'p', parentId: '', price: 6800, seen: { after: 'last', version: 3 } }]);
});

test('a coupon that has just ended closes the window and shows the shop as it is now', async () => {
  const out = await couponShop(20000, `
    api.refuse = 'coupon_expired'; press('[data-buy]'); await flush();
    delete world.products[0].coupons; world.coupons = [];
    press('[form="buy-form"][type=submit]'); await flush(); await flush();
    return [dialog.open, root.querySelector('.product__price').textContent, said, root.querySelectorAll('.ticket').length];`);
  assert.deepEqual(out, [false, '¥68', ['优惠券已过期，请确认新的价格'], 0]);
});

test('Alipay takes what is missing after the coupon, and a changed choice changes it', async () => {
  const out = await couponShop(1200, `
    press('[data-buy]'); await flush(); const first = text(); pick('small'); const second = text();
    press('[form="buy-form"][type=submit]'); await flush(); return { first, second, sent, went };`);
  assert.match(out.first, /支付宝支付 ¥46\.00/);
  assert.match(out.second, /支付宝支付 ¥51\.00/);
  assert.deepEqual(out.sent[1], ['topup', { amount: 5100, buy: { productId: 'p', parentId: '', price: 6300, seen: { after: 'last', version: 3 }, coupon: 'small' } }]);
  assert.equal(out.went[0], '/pay/1');
});

test('topping up first comes back to the coupon that was chosen, also to none', async () => {
  for (const [choice, amount, price] of [['small', '51.00', '¥63.00'], ['', '56.00', '¥68.00']]) {
    const steps = `press('[data-buy]'); await flush(); pick(${JSON.stringify(choice)});`;
    assert.equal(await couponShop(1200, `${steps} press('#buy-topup'); await flush(); return root.querySelector('#topup-amount').value;`), amount);
    // The money is there by the time the balance is read.
    const [open, window, last] = await couponShop(1200, `${steps} world.wallet.cash = 20000; press('#buy-topup'); await flush(); await flush(); return [dialog.open, text(), went.at(-1)];`);
    assert.equal(open, true);
    assert.ok(window.includes(`付款 ${price}`), window);
    assert.deepEqual(last, ['shop', { id: 'p', parent: '', coupon: choice }]);
  }
});

test('a code is looked at first and taken with a second press, never while typing', async () => {
  const out = await couponShop(0, `
    const asked = []; let claims = 0;
    api.redeemLook = async code => { asked.push(code); if (code !== 'good') throw Object.assign(new Error(code === 'gift' ? 'x' : '兑换码不对，请检查后重新输入'), { status: 400 }); return { kind: 'coupon', coupon: { name: '新年券', amount: 500, min: 5000, state: 'open', expiresAt: new Date(Date.now() + 9e8).toISOString() } }; };
    const idems = [];
    api.redeem = async (code, idem) => { claims++; idems.push(idem); if (claims === 1) throw Object.assign(new Error('断线'), { status: 0 }); return { kind: 'coupon', coupon: { amount: 500 } }; };
    press('[data-redeem]'); await flush();
    const input = dialog.querySelector('#redeem-code'), type = v => { input.value = v; input.dispatchEvent(new Event('input', { bubbles: true })); };
    for (const v of ['b', 'ba', 'bad']) type(v); await flush();
    const typing = asked.length;
    press('#redeem-ok'); await flush(); const wrong = text();
    type('good'); press('#redeem-ok'); await flush(); const found = text(), before = claims;
    press('#redeem-ok'); await flush(); const lost = dialog.dataset.phase;
    [...dialog.querySelectorAll('button')].find(b => /核对/.test(b.textContent))?.click(); await flush(); await flush();
    return { typing, asked, wrong, found, before, lost, claims, same: new Set(idems).size, said, open: dialog.open };`);
  assert.equal(out.typing, 0);
  assert.deepEqual(out.asked, ['bad', 'good']);
  assert.match(out.wrong, /兑换码不对/);
  assert.match(out.found, /¥5\s*新年券\s*满 ¥50 可用.*领取/);
  assert.deepEqual([out.before, out.lost, out.claims, out.same, out.said, out.open], [0, 'uncertain', 2, 1, ['领到 ¥5 优惠券'], false]);
});

test('a code of a kind that this page does not know is not shown as a coupon', async () => {
  const out = await couponShop(0, `api.redeemLook = async () => ({ kind: 'voucher' }); press('[data-redeem]'); await flush(); dialog.querySelector('#redeem-code').value = 'abcd'; press('#redeem-ok'); await flush(); return [text(), dialog.querySelector('#redeem-ok').textContent];`);
  assert.match(out[0], /请刷新页面后再兑换/);
  assert.equal(out[1], '兑换');
});

// A server that forgets to answer once. What it was asked is kept.
const forgetful = `const idems = []; let lost = true; const once = (answer) => async (...a) => { idems.push(a); if (lost) { lost = false; throw Object.assign(new Error('断线'), { status: 0 }); } return answer; };
  const accounts = { id: 'x', name: 'Plus 独享账号', effect: 'exclusive', plan: 'plus', days: 28, price: 6300, listPrice: 6800, listName: '普通价', priceName: '弦月', stock: 1, allowQueue: true, version: 4, gift: true, coupons: [{ id: 'big', off: 800, price: 5500 }] };
  const code = { id: 'g', code: 'K7QM-3XRD-9FWT-HB2V', tail: 'HB2V', name: 'Plus 独享账号', plan: 'plus', days: 28, price: 6300, status: 'open', at: new Date().toISOString() };
  world.gifts = true; world.products = [accounts]; show('wallet'); await flush(); show('shop'); await flush(); await flush();`;

test('a gift is paid for once although the answer got lost, and never with a coupon', async () => {
  const out = await couponShop(10000, `${forgetful}
    api.buyGift = once(code); press('[data-gift]'); await flush(); const asks = text();
    press('[form="gift-form"]'); press('[form="gift-form"]'); await flush(); await flush();
    const check = [...dialog.querySelectorAll('button')].find(b => /核对/.test(b.textContent)); check?.click(); await flush(); await flush(); await flush();
    return { asks, idems, shown: text() };`);
  assert.match(out.asks, /普通价¥68\.00弦月优惠-¥5\.00价格¥63\.00/);
  assert.doesNotMatch(out.asks, /优惠券/);
  assert.equal(out.idems.length, 2);
  assert.deepEqual(out.idems[0], out.idems[1]);
  const { idem, ...body } = out.idems[0][0];
  assert.deepEqual(body, { productId: 'x', price: 6300, seen: { version: 4 }, card: { cover: 'moon' } });
  assert.match(out.shown, /K7QM-3XRD-9FWT-HB2V.*\/gift\/#gift=K7QM-3XRD-9FWT-HB2V/);
});

test('a gift is given back once although the answer got lost', async () => {
  const out = await couponShop(10000, `${forgetful}
    world.giftCodes = true; let back = 0; api.gifts = async () => ({ gifts: [{ ...code, status: back ? 'returned' : 'open', ...(back && { code: undefined }) }] });
    api.returnGift = async () => { back++; throw Object.assign(new Error('断线'), { status: 0 }); };
    show('wallet'); await flush(); await flush(); press('[data-bills="gifts"]'); press('[data-return-gift]'); await flush(); const asks = text();
    press('[form="return-form"]'); await flush(); await flush();
    [...dialog.querySelectorAll('button')].find(b => /核对/.test(b.textContent)).click(); await flush(); await flush(); await flush(); await flush();
    return { asks, back, said, open: dialog.open, list: root.querySelector('#bill-list').textContent };`);
  assert.match(out.asks, /退回后这个码不能再兑换，¥63\.00 退回余额/);
  assert.deepEqual([out.back, out.open, out.said], [1, false, ['礼品码已退回，金额已退回余额']]);
  assert.match(out.list, /已退回/);
});

test('without enough money a gift leads to the top-up, and back to the gift', async () => {
  const out = await couponShop(1000, `${forgetful}
    press('[data-gift]'); await flush(); press('[form="gift-form"]'); await flush(); await flush();
    const amount = root.querySelector('#topup-amount').value; world.wallet.cash = 9000; show('wallet'); await flush(); await flush(); await flush();
    return { went, amount, back: text() };`);
  assert.deepEqual([out.went[0][0], out.went[0][1].id, out.went[0][1].gift], ['wallet', 'x', true]);
  assert.equal(out.amount, '53.00');
  assert.match(out.back, /送人.*付款 ¥63\.00/);
});

test('a gift code is looked at first, then taken, also if the answer got lost', async () => {
  const out = await couponShop(0, `${forgetful}
    api.redeemLook = async () => ({ kind: 'gift', gift: { name: 'Plus 独享账号', plan: 'plus', days: 28, waits: true } });
    api.redeem = once({ kind: 'gift', order: { status: 'queued' } });
    press('[data-redeem]'); await flush(); dialog.querySelector('#redeem-code').value = 'k7qm3xrd9fwthb2v'; press('#redeem-ok'); await flush(); const found = text();
    press('#redeem-ok'); await flush(); await flush();
    [...dialog.querySelectorAll('button')].find(b => /核对/.test(b.textContent))?.click(); await flush(); await flush(); await flush();
    return { found, idems, said, went, open: dialog.open };`);
  assert.match(out.found, /Plus 独享账号28 天，补货后交付.*领取/);
  assert.equal(out.idems.length, 2);
  assert.deepEqual(out.idems[0], out.idems[1]);
  assert.ok(out.said.includes('领取成功，已进入队列'), out.said.join());
  assert.deepEqual(out.went.at(-1)[0], 'orders');
  assert.equal(out.open, false);
});

test('cancelling an order speaks of its coupon only if that comes back', async () => {
  const out = await couponShop(0, `
    const order = { id: 'o', name: '商品', effect: 'manual', status: 'queued', ahead: 0, paidAt: new Date().toISOString(), cash: 5800, bonus: 0, refundedCash: 0, refundedBonus: 0 }, seen = [];
    api.wallet = async () => ({ wallet: world.wallet, topups: [], entries: [{ id: 1, kind: 'order', ref: 'o', note: '商品', cash: -5800, bonus: 0, at: order.paidAt }] });
    for (const coupon of [{}, { couponOff: 1000 }, { couponOff: 1000, couponTaken: true }]) {
      api.orders = async () => ({ orders: [{ ...order, ...coupon }], next: 0 });
      show('wallet'); await flush(); await flush(); press('[data-cancel-order]'); await flush(); seen.push(text()); press('[data-modal-cancel]'); await flush();
    }
    return seen;`);
  assert.deepEqual(out.map(t => t.includes('优惠券')), [false, true, false], out.join('\n'));
  for (const t of out) assert.match(t, /取消「商品」，¥58\.00 全额退回余额/);
});

// One thing at a time is said at the top of the first page.
const newsShop = more => ({ products: [], wallet: { cash: 0, bonus: 0 }, topupMin: 100, topupMax: 200000, ...more });
const oneCoupon = { id: 'c', name: '新人券', amount: 500, expiresAt: '2099-01-01T00:00:00Z', state: 'open', tell: 'new' };
const goalAnswer = fresh => ({ code: 'ABC', status: 'active', maxUses: 0, used: 0, invited: 1, pending: 0, earned: 600, rebateBp: 1000, rebateDays: 7, rebates: [],
  goal: { steps: [{ need: 1, amount: 500, got: true }, { need: 3, amount: 1000 }], counted: 1, soon: [], rewards: 500, min: 5000, code: 'ABC', friends: [{ name: 'f***', state: 'counted', pending: 0, paid: 600 }], ...(fresh && { fresh }) } });
const newsText = () => page.locator('#level-up').innerText();

test('news about an invitation wait for those about a coupon, and closing them is final', async () => {
  const requests = await openPortal(customer(), '', [], { '/api/shop': newsShop({ coupons: [oneCoupon], invite: { kind: 'near', steps: [2], need: 3, amount: 1000 } }) });
  await page.locator('#level-up section').waitFor();
  assert.match(await newsText(), /收到一张 ¥5 优惠券/);
  assert.equal(await page.locator('#level-up section').count(), 1);
  await page.locator('[data-coupon-close]').click();
  assert.match(await newsText(), /再邀请 1 位，多返 10 元/);
  await page.locator('[data-invite-close]').click();
  assert.equal(await page.locator('#level-up').isHidden(), true);
  assert.deepEqual(requests.filter(([url]) => url.endsWith('/seen')).map(([url, body]) => [new URL(url).pathname, JSON.parse(body)]),
    [['/api/shop/coupons/seen', { ids: ['c'] }], ['/api/invite/seen', { kind: 'near', steps: [2] }]]);
});

test('a reward that has come is said until its page was opened, and that page says it first', async () => {
  const requests = await openPortal(customer(), '', [], { '/api/shop': newsShop({ invite: { kind: 'got', steps: [1], need: 1, amount: 500 } }), '/api/invite': goalAnswer({ need: 1, amount: 500, steps: [1] }) });
  await page.locator('#level-up section').waitFor();
  assert.match(await newsText(), /邀请满 1 位，获得 5 元奖励/);
  assert.equal(requests.some(([url]) => url.endsWith('/seen')), false, 'seeing the line is not enough');
  await page.locator('[data-invite-go]').click();
  await page.locator('.lead--goal').waitFor();
  assert.equal(await page.locator('.lead--goal h1').innerText(), '邀请满 1 位，获得 5 元奖励');
  assert.match(await page.locator('.lead--goal').innerText(), /再邀请 2 位，多返 10 元/);
  assert.deepEqual(requests.filter(([url]) => url.endsWith('/seen')).map(([, body]) => JSON.parse(body)), [{ kind: 'got', steps: [1] }]);
  await page.locator('#portal-nav [data-view="service"]').click();
  assert.equal(await page.locator('#level-up').isHidden(), true);
  // What was remembered of the page is already without it.
  await page.route('https://motion.test/api/invite', () => {});
  await page.locator('#portal-nav [data-view="invite"]').click();
  assert.equal(await page.locator('.lead--goal h1').innerText(), '再邀请 2 位，多返 10 元');
});

test('without rewards the invitation page is the one it was', async () => {
  const { goal, ...plain } = goalAnswer();
  const requests = await openPortal(customer(), '', [], { '/api/shop': newsShop({}), '/api/invite': plain });
  await page.locator('#portal-nav [data-view="invite"]').click();
  await page.locator('#invite-code').waitFor();
  assert.match(await page.locator('#portal-shop').innerText(), /我的邀请码\s*ABC\s*复制邀请链接\s*复制邀请码\s*好友下单返 10%，交付 7 天后到账。/);
  assert.equal(await page.locator('.goal, #level-up section').count(), 0);
  assert.equal(requests.some(([url]) => url.endsWith('/seen')), false);
});

test('what rewards would pay is known before they can be saved, and only for what is in the form', async () => {
  const result = await page.evaluate(async () => {
    const { createShopAdmin } = await import('/admin/shop.js'), { api } = await import('/api.js');
    const steps = [{ need: 1, amount: 500 }, { need: 3, amount: 1000 }, { need: 0, amount: 0 }, { need: 0, amount: 0 }], sum = { joined: 0, counted: 0, waiting: 0, rewards: 0, rebates: 0, spent: 0, paid: 0 };
    let version = 7, read = async () => ({ open: 0, version, steps, min: 5000, sum, users: [] }), refuse = true;
    const asked = [], saved = [], tried = [], out = {};
    api.shopAdmin = async path => path === '/goal' ? read() : path === '/groups' ? { groups: [] } : { invites: [] };
    api.shopChange = async (method, path, body) => {
      if (path === '/goal/try') { asked.push(body); return new Promise((resolve, reject) => tried.push(Object.assign(resolve, { reject }))); }
      saved.push(body);
      if (refuse) { refuse = false; throw Object.assign(new Error('现在保存会发给 3 人，共 20.00 元，请确认后再保存'), { status: 409, code: 'goal_due' }); }
      version++;
      return { ok: true };
    };
    const admin = createShopAdmin({ workspace: () => root, dialogs: controller, toast() {}, snapshot: () => ({}), openModal: (title, bodyHTML, footHTML) => controller.open({ title, bodyHTML, footHTML }) });
    const flush = async () => { for (let i = 0; i < 6; i++) await new Promise(resolve => setTimeout(resolve, 0)); };
    const typed = () => new Promise(resolve => setTimeout(resolve, 280)), act = () => document.querySelector('[form=shop-edit][type=submit]'), state = () => [act().textContent, act().disabled];
    const set = (id, v) => { const e = document.querySelector(id); e.value = v; e.dispatchEvent(new Event('input', { bubbles: true })); };
    admin.open('invites'); admin.show(); await flush();
    root.querySelector('[data-goal-edit]').click();
    await typed(); tried.shift()({ people: 0, amount: 0 }); await flush(); out.closed = state();
    set('#goal-open', '2'); out.typing = state(); await typed();
    set('#goal-need-0', '2'); await typed();
    tried[0]({ people: 9, amount: 9900 }); await flush(); out.late = state(); // the answer to what was there before
    act().click(); await flush(); out.early = saved.length;
    controller.close(); saved.length = 0; tried.length = 0; asked.length = 0;
    root.querySelector('[data-goal-edit]').click(); set('#goal-open', '2'); await typed();
    const unknown = document.querySelector('#goal-unknown'), told = () => [...state(), unknown.hidden, unknown.textContent.trim()];
    tried.shift().reject(Object.assign(new Error('连不上'), { status: 0 })); await flush(); act().click(); await flush(); out.failed = [told(), saved.length];
    unknown.querySelector('button').click(); out.retrying = told().slice(0, 3); await typed();
    tried.shift()({ people: 2, amount: 1000 }); await flush(); out.known = [...state(), document.querySelector('#goal-due').textContent.trim()];
    act().click(); await flush(); out.refused = [saved[0].due, document.querySelector('dialog').open, act().disabled];
    await typed(); tried.shift()({ people: 3, amount: 2000 }); await flush(); out.again = state();
    let finish; read = () => new Promise(resolve => { finish = () => resolve({ open: 2, version, steps, min: 5000, sum, users: [] }); });
    act().click(); await flush();
    out.saved = [saved[1], document.querySelector('dialog').open, root.querySelector('#shop-body').inert];
    finish(); await flush(); out.after = root.querySelector('#shop-body').inert;
    read = async () => ({ open: 2, version, steps, min: 5000, sum, users: [] });
    root.querySelector('[data-goal-edit]').click(); set('#goal-need-1', ''); out.half = state(); act().click(); await flush();
    out.error = document.querySelector('[data-error]').textContent; out.sent = saved.length;
    return out;
  });
  assert.deepEqual(result.closed, ['保存', false]);
  assert.deepEqual(result.typing, ['保存', true]);
  assert.deepEqual(result.late, ['保存', true], 'an answer about other numbers counts for nothing');
  assert.equal(result.early, 0);
  assert.deepEqual(result.failed, [['保存', true, false, '连不上 重试'], 0], 'nobody knows what it pays, so it cannot be saved');
  assert.deepEqual(result.retrying, ['保存', true, true]);
  assert.deepEqual(result.known, ['保存并发放 ¥10.00', false, '保存后马上发给 2 人，共 ¥10.00']);
  assert.deepEqual(result.refused, [{ people: 2, amount: 1000 }, true, true]);
  assert.deepEqual(result.again, ['保存并发放 ¥20.00', false]);
  assert.deepEqual(result.saved, [{ open: 2, min: 5000, steps: [{ need: 1, amount: 500 }, { need: 3, amount: 1000 }, { need: 0, amount: 0 }, { need: 0, amount: 0 }], version: 7, due: { people: 3, amount: 2000 } }, false, true]);
  assert.equal(result.after, false);
  assert.deepEqual([result.half, result.error, result.sent], [['保存', false], '第 2 档的人数须为 1 至 1000', 2]);
});

// ---------- buying together ----------

const together = `${forgetful}
  const team = { id: 'team_1', code: 'K7QM3XRD9FWT', productId: 'x', name: 'Plus 独享账号', plan: 'plus', days: 28, price: 6100, need: 3, status: 'waiting', in: true, started: true, seat: 'ord_1', people: [{ name: '我', me: true }], endsAt: new Date(Date.now() + 8.64e7).toISOString(), at: new Date().toISOString() };
  const deal = { price: 6100, need: 3, hours: 24, offer: 7, base: 6800, baseName: '普通价' }; let seen = team; accounts.team = deal;
  const looks = []; api.lookTeam = async code => { looks.push(code); return seen; }; api.teams = async () => ({ teams: [seen] });
  show('wallet'); await flush(); show('shop'); await flush(); await flush();
  const check = async () => { [...dialog.querySelectorAll('button')].find(b => /核对/.test(b.textContent))?.click(); for (let i = 0; i < 5; i++) await flush(); };`;

test('a team is started once although the answer got lost, and its page follows', async () => {
  const out = await couponShop(10000, `${together}
    api.joinTeam = once(team); press('[data-team-new]'); await flush(); const asks = text();
    press('[form="team-form"]'); press('[form="team-form"]'); await flush(); await flush(); await check();
    return { asks, idems, went, open: dialog.open, page: root.textContent.replace(/\\s+/g, ' '), said };`);
  assert.match(out.asks, /开团.*普通价¥68\.00拼团优惠-¥7\.00价格¥61\.00账户余额¥100\.00付款后余额¥39\.00 24 小时内凑够 3 人就各自交付，没凑够全额退回余额/);
  assert.doesNotMatch(out.asks, /优惠券|弦月/);
  assert.equal(out.idems.length, 2);
  assert.deepEqual(out.idems[0], out.idems[1]);
  const { idem, ...body } = out.idems[0][0];
  assert.deepEqual(body, { productId: 'x', code: '', offer: 7, price: 6100, seen: { after: 'last', version: 4 } });
  assert.deepEqual(out.went.at(-1), ['team', { code: 'K7QM3XRD9FWT' }]);
  assert.equal(out.open, false);
  assert.match(out.page, /还差 2 人/);
});

test('without enough money a team leads to the top-up, and back to the window', async () => {
  const out = await couponShop(1000, `${together}
    press('[data-team-new]'); await flush(); const asks = text(); press('#team-topup'); await flush(); await flush();
    const amount = root.querySelector('#topup-amount').value; world.wallet.cash = 9000; show('wallet'); await flush(); await flush(); await flush();
    return { asks, went, amount, back: text() };`);
  assert.match(out.asks, /支付宝支付¥51\.00.*支付宝支付 ¥51\.00/);
  assert.equal(out.amount, '51.00');
  const [name, back] = out.went.at(-1);
  assert.deepEqual([name, back.id, back.team], ['shop', 'x', true]);
  assert.match(out.back, /开团.*付款开团 ¥61\.00/);
});

test('leaving a team pays back once although the answer got lost', async () => {
  const out = await couponShop(10000, `${together}
    api.joinTeam = async () => team; press('[data-team-new]'); await flush(); await new Promise(r => setTimeout(r, 520)); press('[form="team-form"]'); await flush(); await flush(); await flush();
    let left = 0; const places = []; api.leaveTeam = async (id, seat) => { left++; places.push(seat); seen = { ...team, in: undefined, left: true, people: [], status: 'failed', own: 6800 }; throw Object.assign(new Error('断线'), { status: 0 }); };
    press('[data-team-leave]'); await flush(); const asks = text(); press('[form="leave-form"]'); await flush(); await flush(); await check();
    return { asks, left, places, said, open: dialog.open, page: root.textContent };`);
  assert.deepEqual(out.places, ['ord_1']);
  assert.match(out.asks, /退出拼团¥61\.00 退回余额。团里没有其他人，这个团就结束了/);
  assert.deepEqual([out.left, out.open, out.said.at(-1)], [1, false, '已退出，款项已退回余额']);
  assert.match(out.page, /这个团结束了/);
});

test('a friend sees the team first, registers without a code and lands in it', async () => {
  const code = 'K7QM3XRD9FWT', team = { id: '', code, productId: 'x', name: 'Plus 独享账号', plan: 'plus', days: 28, price: 6100, list: 6800, need: 3, status: 'waiting', people: [{ name: '小' }], endsAt: new Date(Date.now() + 8.64e7).toISOString() };
  const requests = [];
  page.setDefaultTimeout(4000);
  let state = null;
  await page.route('https://motion.test/index.html', route => route.fulfill({ path: new URL('../index.html', import.meta.url).pathname }));
  await page.route('https://motion.test/api/**', route => {
    const path = new URL(route.request().url()).pathname;
    requests.push([path, route.request().postData()]);
    if (path === '/api/state') return state ? route.fulfill({ json: { ...state, serverTime: new Date().toISOString() } }) : route.fulfill({ status: 401, json: {} });
    if (path === '/api/auth/register') state = customer();
    const shop = { products: [], wallet: { cash: 0, bonus: 0 }, topupMin: 100, topupMax: 200000, canTopup: true };
    return route.fulfill({ json: { '/api/team/look': team, '/api/shop': shop, '/api/shop/orders': { orders: [] }, '/api/shop/teams/look': { ...team, id: 'team_1', own: 6800, deal: { price: 6100, need: 3, base: 6800, baseName: '普通价' } } }[path] || {} });
  });
  await page.goto('https://motion.test/index.html#group=' + code);
  await page.locator('.guest__plan').waitFor();
  assert.equal(new URL(page.url()).hash, '#group=' + code, 'another browser can take the address over');
  await page.locator('[data-guest=register]').click();
  assert.equal(await page.locator('#reg-invite').isVisible(), false);
  assert.match(await page.locator('#auth-team').textContent(), /还差 2 人/);
  assert.equal(await page.evaluate(() => document.activeElement.id), 'reg-user');
  await page.locator('#reg-user').fill('bob');
  await page.locator('#reg-pass').fill('correct horse');
  await page.locator('#reg-again').fill('correct horse');
  await page.locator('#register-form [type=submit]').click();
  await page.locator('[data-team-join]').waitFor();
  assert.deepEqual(JSON.parse(requests.find(r => r[0] === '/api/auth/register')[1]), { team: code, username: 'bob', password: 'correct horse' });
  assert.equal(new URL(page.url()).hash, '');
  assert.equal(await page.locator('#portal-nav [aria-current=page]').textContent(), '商店');
  // Signed out again, the form asks for a code as before.
  state = null;
  await page.locator('#btn-account').click();
  await page.locator('#btn-portal-logout').click();
  await page.locator('#portal-login').waitFor();
  await page.locator('[data-auth-mode=register]').click();
  assert.equal(await page.locator('#reg-invite').isVisible(), true);
  assert.equal(await page.locator('#auth-team').isVisible(), false);
});

test('a gift that was accepted before opens in front of the team, not instead of it', async () => {
  const code = 'K7QM3XRD9FWT', team = { id: '', code, productId: 'x', name: 'Plus 独享账号', plan: 'plus', days: 28, price: 6100, list: 6800, need: 3, status: 'waiting', people: [{ name: '小' }], endsAt: new Date(Date.now() + 8.64e7).toISOString() };
  page.setDefaultTimeout(4000);
  let state = null;
  await page.route('https://motion.test/index.html', route => route.fulfill({ path: new URL('../index.html', import.meta.url).pathname }));
  await page.route('https://motion.test/api/**', route => {
    const path = new URL(route.request().url()).pathname;
    if (path === '/api/state') return state ? route.fulfill({ json: { ...state, serverTime: new Date().toISOString() } }) : route.fulfill({ status: 401, json: {} });
    if (path === '/api/auth/register') state = customer();
    const gift = { name: 'Plus 独享账号', plan: 'plus', days: 28 };
    const shop = { products: [], redeem: true, wallet: { cash: 0, bonus: 0 }, topupMin: 100, topupMax: 200000, canTopup: true };
    return route.fulfill({ json: { '/api/team/look': team, '/api/gift': { open: true }, '/api/gift/look': gift, '/api/shop/redeem/look': { kind: 'gift', gift }, '/api/shop': shop, '/api/shop/orders': { orders: [] }, '/api/shop/teams/look': { ...team, id: 'team_1', own: 6800, deal: { price: 6100, need: 3, base: 6800, baseName: '普通价' } } }[path] || {} });
  });
  await page.goto('https://motion.test/index.html#redeem=K7QM-3XRD-9FWT-HB2V');
  await page.locator('#reg-invite').waitFor();
  await page.evaluate(c => { location.hash = 'group=' + c; }, code);
  await page.locator('[data-guest=register]').click();
  await page.locator('#reg-user').fill('bob');
  await page.locator('#reg-pass').fill('correct horse');
  await page.locator('#reg-again').fill('correct horse');
  await page.locator('#register-form [type=submit]').click();
  await page.locator('#portal-modal[open]').waitFor();
  assert.match(await page.locator('#portal-modal').textContent(), /兑换/);
  await page.locator('[data-team-join]').waitFor({ state: 'attached' }); // its own request may answer later
  assert.equal(await page.locator('[data-team-join]').count(), 1);
});

// Seconds pass quickly on these pages.
const quick = 'const real = window.setInterval; window.setInterval = (f, ms) => real(f, ms / 100);';

test('changed conditions are shown again before anything is paid', async () => {
  const out = await couponShop(10000, `${together}
    let asked = 0; api.joinTeam = async () => { asked++; throw Object.assign(new Error('拼团条件有变动，请重新确认'), { status: 409, code: 'team_changed' }); };
    press('[data-team-new]'); await flush(); await new Promise(r => setTimeout(r, 520));
    accounts.team = { ...deal, need: 10, hours: 1, offer: 8 }; press('[form="team-form"]'); for (let i = 0; i < 4; i++) await flush();
    const closed = !dialog.open; press('[data-team-new]'); await flush();
    return { asked, closed, said, next: text() };`);
  assert.deepEqual([out.asked, out.closed, out.said], [1, true, ['拼团条件有变动，请重新确认']]);
  assert.match(out.next, /1 小时内凑够 10 人/);
});

for (const [name, open] of [['the page of a team', "press('[data-team]');"],
  ['the list of teams', "press('[data-go=teams]');"], ['the shop', "show('wallet'); await flush(); show('shop');"]]) {
  test(`${name} asks until it knows what became of a team, also after the connection was lost`, async () => {
    const out = await couponShop(10000, `${quick}${together}
      const ends = Date.now() + 1500; Object.assign(team, { endsAt: new Date(ends).toISOString() }); world.teams = [team]; world.hasTeams = true;
      show('wallet'); await flush(); show('shop'); for (let i = 0; i < 4; i++) await flush();
      ${open} for (let i = 0; i < 4; i++) await flush();
      const shares = () => root.querySelectorAll('[data-team-share]').length, before = [shares(), root.textContent.includes('正在确认结果')];
      let tries = 0; const offline = () => { tries++; throw Object.assign(new Error('断线'), { status: 0 }); }; const was = { ...api };
      Object.assign(api, { shop: async () => offline(), lookTeam: async () => offline(), teams: async () => offline(), orders: async () => offline() });
      await new Promise(r => setTimeout(r, ends - Date.now() + 400));
      const during = [shares(), root.textContent.includes('正在确认结果'), tries > 3, root.querySelector('[data-ends]') === null];
      seen = { ...team, status: 'failed', own: 6800 }; world.teams = undefined; Object.assign(api, was);
      await new Promise(r => setTimeout(r, 400));
      const after = root.textContent.replace(/\\s+/g, ' '); tries = 0; api.lookTeam = async () => { tries++; return seen; }; await new Promise(r => setTimeout(r, 300));
      return { before, during, after, still: tries, said };`);
    assert.equal(out.before[0] > 0, true);
    assert.equal(out.before[1], false);
    assert.deepEqual(out.during, [0, true, true, true]);
    assert.doesNotMatch(out.after, /正在确认结果/);
    if (name !== 'the shop') assert.match(out.after, /没拼成/);
    assert.equal(out.still, 0, 'nothing is left to ask');
    assert.doesNotMatch(out.said.join(), /断线/, 'nobody is told about it');
  });
}

test('the page of a team asks only about the team, and reads the shop once when it is full', async () => {
  const out = await couponShop(10000, `${quick}${together}
    world.teams = [team]; world.hasTeams = true; show('wallet'); await flush(); show('shop'); for (let i = 0; i < 4; i++) await flush();
    press('[data-team]'); for (let i = 0; i < 4; i++) await flush();
    const asked = { shop: 0, orders: 0, team: 0 }, count = (name, key) => { const was = api[name]; api[name] = (...args) => { asked[key]++; return was(...args); }; };
    count('shop', 'shop'); count('orders', 'orders'); count('lookTeam', 'team');
    const some = async () => { const n = asked.team; for (let i = 0; i < 100 && asked.team < n + 3; i++) await new Promise(r => setTimeout(r, 20)); await flush(); return { ...asked, text: root.textContent.replace(/\\s+/g, ' ') }; };
    const idle = await some(); seen = { ...team, people: [...team.people, { name: '小' }] };
    const joined = await some(); seen = { ...seen, status: 'done', order: 'ord_1', people: [...seen.people, { name: '林' }] };
    await new Promise(r => setTimeout(r, 400)); const full = { ...asked, text: root.textContent.replace(/\\s+/g, ' ') };
    return { idle, joined, full };`);
  assert.equal(out.idle.team >= 3, true);
  assert.match(out.idle.text, /还差 2 人/);
  assert.match(out.joined.text, /还差 1 人/);
  assert.deepEqual([out.joined.shop, out.joined.orders], [0, 0]);
  assert.doesNotMatch(out.full.text, /还差/);
  assert.equal(out.full.shop, 1);
});

test('whoever does not want to wait for the result can leave', async () => {
  const out = await couponShop(10000, `${quick}${together}
    Object.assign(team, { endsAt: new Date(Date.now() - 1000).toISOString() }); world.teams = [team]; world.hasTeams = true;
    show('wallet'); await flush(); show('shop'); for (let i = 0; i < 4; i++) await flush();
    press('[data-team]'); for (let i = 0; i < 4; i++) await flush();
    const waiting = root.textContent.includes('正在确认结果'), places = [];
    api.leaveTeam = async (id, seat) => { places.push([id, seat]); seen = { ...team, in: undefined, left: true, people: [], status: 'failed', own: 6800 }; return seen; };
    press('[data-team-leave]'); await flush(); const asks = text(); await new Promise(r => setTimeout(r, 520)); press('[form="leave-form"]'); for (let i = 0; i < 6; i++) await flush();
    return { waiting, places, asks, after: root.textContent.replace(/\\s+/g, ' ') };`);
  assert.equal(out.waiting, true);
  assert.match(out.asks, /61/);
  assert.deepEqual(out.places, [['team_1', 'ord_1']]);
  assert.doesNotMatch(out.after, /正在确认结果/);
});

/** Two users one after the other in the same page. Answers can be held back. */
async function twoUsers(hash, now) {
  page.setDefaultTimeout(4000);
  await page.addInitScript(quick);
  const held = [], world = { now, hold: '' };
  await page.route('https://motion.test/index.html', route => route.fulfill({ path: new URL('../index.html', import.meta.url).pathname }));
  await page.route('https://motion.test/api/**', async (route) => {
    const path = new URL(route.request().url()).pathname, json = world.now(path, route.request().postDataJSON());
    if (world.hold === path) await new Promise(r => held.push(r));
    await (json === null ? route.fulfill({ status: 401, json: {} }) : route.fulfill({ json })).catch(() => {});
  });
  await page.goto('https://motion.test/index.html' + hash);
  return { world, held, async release() { world.hold = ''; for (const go of held.splice(0)) go(); await page.waitForTimeout(150); } };
}
const aTeam = (code, more) => ({ id: 'team_' + code[0], code, productId: 'x', name: 'Plus 独享账号', plan: 'plus', days: 28, price: 6100, need: 3, status: 'waiting', people: [{ name: '小' }], endsAt: new Date(Date.now() + 8.64e7).toISOString(), ...more });

test('an answer for the user before never shows up for the next one', async () => {
  let who = 'a';
  const answer = path => ({ '/api/state': who && { ...customer(), tenantId: who, loginInstance: who, tenants: [{ id: who, name: who, userKind: 'exclusive' }], serverTime: new Date().toISOString() },
    '/api/shop': { products: [], wallet: { cash: who === 'a' ? 55500 : 700, bonus: 0 }, topupMin: 100, topupMax: 200000, canTopup: true }, '/api/shop/orders': { orders: [] },
    '/api/team/look': aTeam('AAAAAAAAAAAA', { now: new Date().toISOString() }),
    '/api/shop/teams/look': aTeam('AAAAAAAAAAAA', who === 'a' ? { in: true, seat: 's', people: [{ name: 'a', me: true }] } : { own: 6800, deal: { price: 6100, need: 3 } }) })[path] ?? (path === '/api/state' ? null : {});
  const s = await twoUsers('#group=AAAAAAAAAAAA', answer);
  await page.locator('.team__title').waitFor();
  assert.equal(await page.locator('#site-balance').textContent(), '¥555.00');
  s.world.hold = '/api/shop/teams/look'; // of the quiet refresh
  while (!s.held.length) await page.waitForTimeout(20);
  s.world.hold = '';
  who = '';
  await page.locator('#btn-account').click();
  await page.locator('#btn-portal-logout').click();
  await page.locator('#portal-login').waitFor();
  // The next one has the link of the same team.
  await page.evaluate(() => { location.hash = 'group=AAAAAAAAAAAA'; });
  await page.locator('[data-guest=login]').click();
  who = 'b';
  await page.locator('#portal-user').fill('b');
  await page.locator('#portal-key').fill('correct horse');
  await page.locator('#portal-login-submit').click();
  await page.waitForFunction(() => document.querySelector('#site-balance').textContent === '¥7.00');
  await page.locator('[data-team-join]').waitFor();
  // The next refresh would put it right, so what counts is that it never was there.
  await page.evaluate(() => {
    window.shown = new Set();
    new MutationObserver(() => shown.add(document.querySelector('#site-balance').textContent).add('a place ' + document.querySelectorAll('.seat--me').length)).observe(document.body, { subtree: true, childList: true, characterData: true });
  });
  await s.release();
  assert.deepEqual((await page.evaluate(() => [...shown])).filter(x => x !== '¥7.00' && x !== 'a place 0'), []);
  assert.equal(await page.locator('#site-balance').textContent(), '¥7.00');
  assert.equal(await page.locator('[data-team-join]').count(), 1);
  assert.equal(await page.locator('.seat--me').count(), 0);
});

test('of two links opened one after the other the last one counts, whichever answer is late', async () => {
  const sent = [];
  const s = await twoUsers('', (path, body) => {
    if (path === '/api/auth/register') sent.push(body);
    return path === '/api/state' ? null : path === '/api/team/look' ? aTeam(body.code, { price: body.code[0] === 'A' ? 6100 : 7200, now: new Date().toISOString() }) : {};
  });
  await page.locator('#portal-login').waitFor();
  s.world.hold = '/api/team/look';
  await page.evaluate(() => { location.hash = 'group=AAAAAAAAAAAA'; });
  while (!s.held.length) await page.waitForTimeout(20);
  s.world.hold = '';
  await page.evaluate(() => { location.hash = 'group=BBBBBBBBBBBB'; });
  await page.locator('.guest__price').waitFor();
  await s.release();
  assert.match(await page.locator('.guest__price').textContent(), /¥72/);
  await page.locator('[data-guest=register]').click();
  assert.match(await page.locator('#auth-team').textContent(), /¥72/);
  await page.locator('#reg-user').fill('bob');
  await page.locator('#reg-pass').fill('correct horse');
  await page.locator('#reg-again').fill('correct horse');
  await page.locator('#register-form [type=submit]').click();
  await page.waitForTimeout(100);
  assert.equal(sent[0].team, 'BBBBBBBBBBBB');
});

test('a guest whose clock is wrong sees the right time, and the end of a team', async () => {
  let skew = 5 * 3600000, down = false, status = 'waiting';
  const ends = Date.now() + 1200;
  const s = await twoUsers('#group=AAAAAAAAAAAA', path => path === '/api/state' ? null : path === '/api/team/look' ? aTeam('AAAAAAAAAAAA', { status, endsAt: new Date(ends + skew).toISOString(), now: new Date(Date.now() + skew).toISOString() }) : {});
  await page.route('https://motion.test/api/team/look', route => down ? route.abort() : route.fallback());
  await page.locator('[data-guest=register]').waitFor();
  assert.match(await page.locator('.guest__state').textContent(), /00:00:0[0-2]/);
  down = true;
  await page.getByText('正在确认结果').waitFor();
  assert.equal(await page.locator('[data-guest=register]').count(), 0);
  await page.waitForTimeout(300);
  assert.equal(await page.getByText('正在确认结果').count(), 1, 'no error page');
  down = false; status = 'done';
  await page.getByText('这个团已经满了').waitFor();
  assert.ok(s);
});
