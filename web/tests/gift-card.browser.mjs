// NODE_PATH pointing at playwright-core, node --test web/tests/gift-card.browser.mjs.
// All requests, including the gift-page template, stay in the local fixture.
import { after, afterEach, before, beforeEach, test } from 'node:test';
import assert from 'node:assert/strict';
import { createRequire } from 'node:module';
import { readFile } from 'node:fs/promises';
import { resolve } from 'node:path';

const origin = 'https://cards.test', code = 'K7QM-3XRD-9FWT-HB2V';
const model = { cover: 'birthday', to: '小满', text: '愿你吹过的每一支蜡烛，\n都替你记住一个愿望。', from: '阿澄' };
const product = { id: 'p', name: 'Plus 独享账号', effect: 'exclusive', plan: 'plus', days: 28, price: 9900, stock: 3, version: 1 };
const source = await readFile(new URL('../../internal/server/gifts_http.go', import.meta.url), 'utf8');
const html = source.match(/<!doctype html>[^]*?<\/html>/)[0].replace(/{{with .}}[^]*?{{end}}/, '');
const save = process.env.GIFT_SHOTS;
let browser, page, faults, calls, guest, shop, gift, state, root;
const path = file => new URL('../' + file, import.meta.url).pathname;
before(async () => { browser = await createRequire(import.meta.url)('playwright-core').chromium.launch(); });
after(() => browser?.close());
beforeEach(async () => {
  faults = []; calls = []; guest = false; state = 'open'; root = path('');
  shop = { products: [{ ...product, gift: true }], gifts: true, redeem: true, wallet: { cash: 48000, bonus: 0 }, canTopup: true };
  gift = { ...product, id: 'g', status: 'open', at: '2026-12-26T12:00:00Z', code, tail: code.slice(-4), card: model };
  page = await browser.newPage({ viewport: { width: 1180, height: 826 }, locale: 'zh-CN', colorScheme: 'light', offline: true, deviceScaleFactor: 1.5 });
  page.setDefaultTimeout(5000);
  page.on('pageerror', err => faults.push(err.message));
  await page.route('**/*', route => {
    const req = route.request(), url = new URL(req.url()), p = url.pathname;
    if (url.origin !== origin) return route.abort();
    if (p === '/gift/') return route.fulfill({ contentType: 'text/html', body: html });
    if (!p.startsWith('/api/')) return route.fulfill({ path: resolve(root, p === '/' ? 'index.html' : p.slice(1)) });
    const body = req.postDataJSON();
    calls.push([p, body]);
    if (p === '/api/state' && guest) return route.fulfill({ status: 401, json: {} });
    if (p === '/api/shop/gifts' && body) { gift.card = body.card; shop.giftCodes = true; }
    if (p === '/api/shop/gifts/g/card') gift.card = body.card;
    const replies = {
      '/api/state': { role: 'tenant', tenantId: 't', tenants: [{ id: 't', name: '小满', userKind: 'exclusive' }], devices: [], grants: [], accounts: [], serverTime: new Date().toISOString() },
      '/api/shop': shop, '/api/shop/orders': { orders: [] }, '/api/wallet': { wallet: shop.wallet, topups: [], entries: [] },
      '/api/shop/gifts': body ? gift : { gifts: [gift] }, '/api/gift': { open: !!shop.gifts },
      '/api/gift/cover': { status: state, cover: gift.card?.cover || '' }, '/api/gift/look': { ...product, card: gift.card },
      '/api/shop/redeem/look': { kind: 'gift', gift: product },
      '/api/usage/devices': { devices: [] }, '/api/usage/report': { by: 'device', summary: {}, breakdown: [], daily: [] },
    };
    return route.fulfill({ json: replies[p] || {} });
  });
});
afterEach(async () => { await page.close(); assert.deepEqual(faults, []); });
const q = s => page.locator(s);
const click = s => q(s).click();
const mobile = () => page.setViewportSize({ width: 390, height: 844 });
const enter = async () => { await page.goto(origin); await click('[data-view="shop"]'); await q('[data-buy]').waitFor(); };
const follow = () => page.goto(origin + '/gift/#gift=' + code);
async function shot(name, compare = false) {
  if (!save && !compare) return;
  await page.evaluate(async () => { await document.fonts.ready; await Promise.all([...document.images].map(i => i.decode().catch(() => {}))); });
  await page.mouse.move(0, 0);
  await page.waitForTimeout(350);
  assert.equal(await page.evaluate(() => document.documentElement.scrollWidth > innerWidth), false);
  return page.screenshot({ animations: 'disabled', fullPage: true, path: save && resolve(save, name + '.png') });
}

test('gift card editor, purchase and later edit from bills', async () => {
  await enter(); await click('[data-gift]'); await shot('01purchase');
  await click('.card-choice'); await click('[data-cover=birthday]');
  for (const field of ['to', 'from', 'text']) await q('#write-card [name=' + field + ']').fill(model[field]);
  await shot('02editor');
  await mobile();
  await q('#write-card textarea').fill('https://example.invalid');
  assert.equal(await q('[form=write-card]').isDisabled(), true);
  await shot('03invalid');
  await q('#write-card textarea').fill(model.text);
  await click('#preview-card'); await shot('04preview');
  await click('[form=write-card]');
  await q('#gift-form').waitFor();
  await page.waitForTimeout(650); // the payment guard ignores a trailing double tap
  await click('[form=gift-form]');
  await q('#gift-share').waitFor();
  assert.deepEqual(calls.find(([p]) => p === '/api/shop/gifts')[1].card, model);
  await shot('05sent');
  await page.keyboard.press('Escape');
  await click('[data-view=wallet]'); await click('[data-bills=gifts]');
  await click('.bill [popovertarget]'); await click('[data-edit-card]');
  assert.equal(await q('#write-card textarea').inputValue(), model.text);
  await q('#write-card textarea').fill('新的祝福');
  await click('[form=write-card]'); await q('#write-card').waitFor({ state: 'detached' });
  assert.equal(gift.card.text, '新的祝福');
});

test('gift card unwrap, skip and export do not redeem, registration handoff is explicit', async () => {
  guest = true; await mobile(); await follow(); await q('.wrapped').waitFor();
  assert.equal(page.url(), origin + '/gift/');
  assert.deepEqual(calls, [['/api/gift/cover', { code }]]);
  await shot('06cover'); await click('.wrapped');
  await page.getByText('跳过', { exact: true }).click();
  assert.equal(await q('main > button').innerText(), '收下');
  await shot('07inside');
  await click('#save-card'); await q('.parcel-modal .btn--primary:enabled').waitFor();
  assert.deepEqual(await q('.parcel-modal input').evaluateAll(xs => xs.map(x => x.checked)), [false, true, false]);
  await shot('08save');
  const download = page.waitForEvent('download');
  await click('.parcel-modal .btn--primary');
  const result = await download;
  assert.equal(result.suggestedFilename(), '贺卡.png');
  if (save) await result.saveAs(resolve(save, '09share.png'));
  assert.deepEqual(calls.map(x => x[0]), ['/api/gift/cover', '/api/gift/look']);
  await click('main > button'); await q('#reg-gift').waitFor();
  assert.equal(await q('#reg-invite').inputValue(), code);
  assert.equal(page.url(), origin + '/');
  await shot('10register');
});

test('gift card reduced motion, literal text, report and signed-in handoff', async () => {
  await mobile(); await page.emulateMedia({ colorScheme: 'dark', reducedMotion: 'reduce' });
  gift.card = { cover: 'moon', text: '<b>你好</b>，一路顺风！' };
  await follow(); await q('.wrapped').waitFor(); await shot('11dark');
  await click('.wrapped'); await q('.letter').waitFor();
  assert.equal(await q('.letter p').innerText(), gift.card.text);
  assert.equal(await q('main > button').innerText(), '收下');
  await shot('literal');
  await click('#report-card'); await click('dialog .btn--primary'); await page.getByText('已投诉').waitFor();
  await click('main > button'); await q('#redeem-code').waitFor();
  assert.equal(await q('#redeem-code').inputValue(), code);
  assert.equal(calls.some(([p]) => p === '/api/shop/redeem'), false);
});

test('gift card terminal states and no card', async () => {
  await mobile();
  for (state of ['gone', 'taken']) {
    await follow(); await page.getByText(state === 'gone' ? '这份礼物已失效' : '这份礼物已兑换').waitFor(); await shot(state);
    assert.equal(await q('.letter').count(), 0);
  }
  state = 'open'; gift.card = null; await follow(); await q('#redeem-code').waitFor();
  assert.equal(calls.some(([p]) => p === '/api/gift/look'), false);
});

test('gift card off leaves shop, payment and registration unchanged', async () => {
  delete shop.gifts; delete shop.redeem; delete shop.products[0].gift;
  async function render(prefix) {
    guest = false; await enter();
    assert.equal(await q('[data-gift]').count(), 0);
    const out = [await shot(prefix + 'shop', true)];
    await click('[data-buy]'); await q('#buy-form').waitFor();
    out.push(await shot(prefix + 'payment', true));
    guest = true; await page.goto(origin); await click('[data-auth-mode=register]');
    await q('#reg-invite').waitFor(); out.push(await shot(prefix + 'register', true));
    return out;
  }
  const now = await render('off');
  assert.equal(calls.some(([p]) => p === '/api/gift/cover' || p === '/api/gift/look'), false);
  if (process.env.GIFT_BASE_WEB) {
    root = process.env.GIFT_BASE_WEB;
    const before = await render('before');
    for (let i = 0; i < now.length; i++) assert.ok(now[i].equals(before[i]), 'changed pixels in closed view ' + i);
  }
});

test('gift card complaint requires a deliberate per-gift read, then a separate decision', async () => {
  await page.route(origin + '/moderation', r => r.fulfill({ contentType: 'text/html', body: `<!doctype html><html lang="zh-CN"><meta charset="utf-8">
    <link rel="stylesheet" href="/styles.css"><link rel="stylesheet" href="/admin/admin.css"><body class="console">
    <main class="workspace"></main><dialog class="modal"><div class="modal__head"><h2 class="modal__title"></h2></div>
    <div class="modal__body"></div><div class="modal__foot"></div></dialog></body></html>` }));
  await page.goto(origin + '/moderation');
  await page.evaluate(async () => {
    const { createShopAdmin } = await import('/admin/shop.js');
    const { api } = await import('/api.js'), { createModalController } = await import('/modal.js');
    const dialog = document.querySelector('dialog'), dialogs = createModalController({ dialog, title: dialog.querySelector('h2'),
      body: dialog.querySelector('.modal__body'), foot: dialog.querySelector('.modal__foot') });
    const item = { report: 'r', id: 'g', status: 'open', price: 9900, name: 'Plus 独享账号', tail: 'ABCD', buyer: '阿澄', at: '2026-12-26T12:00:00Z' };
    const reports = [item];
    window.actions = [];
    api.shopAdmin = async path => path === '/gifts' ? { batches: [], open: 2, reports } : path ? { gifts: [item] } : { products: [] };
    api.shopChange = async (method, path, data) => {
      window.actions.push([method, path, data]);
      if (data.action === 'view') return { text: '<b>祝福</b>', to: '小满', from: '阿澄' };
      reports.length = 0;
      return { ok: true };
    };
    const admin = createShopAdmin({ workspace: () => document.querySelector('main'), dialogs, snapshot: () => ({}), toast() {},
      openModal: (title, bodyHTML, footHTML) => dialogs.open({ title, bodyHTML, footHTML }) });
    admin.open('gifts'); admin.show();
  });
  await click('[data-gift-list=reports]');
  assert.deepEqual(await page.evaluate(() => window.actions), []);
  assert.doesNotMatch(await q('body').innerText(), /祝福/);
  await click('[data-card-review]'); await q('#card-hide').waitFor();
  assert.match(await q('dialog').innerText(), /<b>祝福<\/b>/);
  await shot('13review');
  await click('#card-hide'); await click('[form=shop-edit]');
  await q('[data-gift-list=reports]').waitFor({ state: 'detached' });
  assert.deepEqual(await page.evaluate(() => window.actions), ['view', 'hide'].map(action => ['POST', '/gifts/sold/g/card', { report: 'r', action }]));
});

test('gift card long message fits narrow screens, default animation finishes automatically', async () => {
  await page.setViewportSize({ width: 320, height: 640 });
  gift.card = { cover: 'thanks', to: '最最亲爱的远方小伙伴小满', text: '祝你快乐'.repeat(15), from: '永远陪你看星星的小伙伴' };
  await follow(); await click('.wrapped');
  await page.getByText('收下', { exact: true }).waitFor();
  assert.equal(await q('.letter p').innerText(), gift.card.text);
  assert.equal(await q('.letter').evaluate(e => e.scrollWidth > e.clientWidth), false);
  await shot('14narrow');
  await click('#save-card'); await q('.parcel-modal .btn--primary:enabled').waitFor();
  await q('dialog [name=to]').check(); await q('dialog [name=from]').check();
  assert.ok(await q('canvas').evaluate(c => c.height > 1440));
});

test('gift card failed read still offers redemption', async () => {
  await page.route(origin + '/api/gift/look', r => r.fulfill({ status: 503, json: {} }));
  await follow(); await click('.wrapped');
  await page.getByText('直接去兑换').click();
  await q('#redeem-code').waitFor();
  assert.equal(await q('#redeem-code').inputValue(), code);
});

test('gift card rejected on an older server requires fresh confirmation to pay without it', async () => {
  const attempts = [];
  await page.route(origin + '/api/shop/gifts', route => {
    const body = route.request().postDataJSON();
    if (!body) return route.fallback();
    attempts.push(body);
    return body.card ? route.fulfill({ status: 409, json: { code: 'cards_closed', error: '贺卡还没有开放' } }) : route.fallback();
  });
  await enter(); await click('[data-gift]'); await page.waitForTimeout(650);
  await click('[form=gift-form]'); await page.getByText('不附贺卡').click();
  await page.waitForTimeout(650);
  assert.equal(attempts.length, 1);
  await click('[form=gift-form]'); await q('#gift-copy').waitFor();
  assert.equal(attempts.length, 2);
  const { card, ...without } = attempts[0];
  assert.deepEqual(card, { cover: 'moon' });
  assert.deepEqual(attempts[1], without);
});

test('gift card default greeting and local exports for all six covers', async () => {
  await mobile(); await page.emulateMedia({ colorScheme: 'dark', reducedMotion: 'reduce' });
  for (const cover of ['moon', 'birthday', 'climb', 'thanks', 'simple', 'newyear']) {
    gift.card = { cover };
    await follow(); await click('.wrapped'); await q('.letter').waitFor();
    assert.equal(await q('.letter p').innerText(), '送你一份小小的惊喜。');
    assert.equal(await q('#report-card').count(), 0);
    if (cover === 'moon') await shot('12darkopen');
    await click('#save-card'); await q('.parcel-modal .btn--primary:enabled').waitFor();
    assert.deepEqual(await q('canvas').evaluate(c => [c.width, c.height]), [1080, 1440]);
    if (save) {
      const download = page.waitForEvent('download');
      await click('.parcel-modal .btn--primary');
      await (await download).saveAs(resolve(save, 'share-' + cover + '.png'));
    }
  }
});

test('gift card editor can be opened and used from the keyboard in dark mode', async () => {
  if (save && process.env.GIFT_BASE_WEB) {
    root = process.env.GIFT_BASE_WEB;
    await enter(); await click('[data-gift]'); await shot('beforepurchase');
    root = path('');
  }
  await page.emulateMedia({ colorScheme: 'dark' });
  await enter(); await q('[data-gift]').press('Enter');
  await q('.card-choice').press('Enter');
  await q('[data-cover=thanks]').press('Space');
  await q('#write-card textarea').fill('谢谢你一直陪着我。');
  await shot('15darkeditor');
  await q('[form=write-card]').press('Enter');
  await q('#gift-form').waitFor();
  assert.equal(await q('.card-choice strong').innerText(), '谢谢有你');
  await page.keyboard.press('Escape');
  await q('#gift-form').waitFor({ state: 'detached' });
  assert.equal(calls.some(([p]) => p === '/api/shop/gifts'), false);
});

test('gift card following a second link in the same tab clears the first letter', async () => {
  await follow(); await click('.wrapped'); await q('.letter').waitFor();
  const next = '9FWT-3XRD-K7QM-HB2V';
  state = 'gone';
  await page.goto(origin + '/gift/#gift=' + next);
  await page.getByText('这份礼物已失效').waitFor();
  assert.equal(await q('.letter').count(), 0);
  assert.equal(page.url(), origin + '/gift/');
  assert.deepEqual(calls.at(-1), ['/api/gift/cover', { code: next }]);
});
